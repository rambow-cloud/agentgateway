package enterprise

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
)

const keySetLabel = "agentgateway.solo.io/virtual-key-set"

type keyChange struct {
	Actor     string            `json:"actor,omitempty"`
	Cluster   string            `json:"cluster"`
	Namespace string            `json:"namespace"`
	KeySet    string            `json:"keySet"`
	ID        string            `json:"id,omitempty"`
	IDs       []string          `json:"ids,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

func (a *API) keyAccess() bool {
	return a.CostManagement && a.Identity != nil && a.caller.user != "" && (a.Identity.fine || slices.Contains(a.caller.roles, "global.Admin"))
}

func (a *API) permitsKey(g grants, access, ns, user string) bool {
	return user != "" && (!a.Identity.fine || user == a.caller.user || g.permits(virtualKeys, access, map[string][]string{"namespace": {ns}, "user": {user}}))
}

func keySet(o *object) bool {
	return o.GetDeletionTimestamp() == nil && o.GetLabels()[keySetLabel] != "" && o.Object["type"] == "Opaque"
}

func writableSet(o *object) bool {
	return keySet(o) && !gitOps(o) && len(o.GetOwnerReferences()) == 0 && o.Object["immutable"] != true
}

func reservedKeyField(field string) bool {
	switch strings.ToLower(field) {
	case "id", "key", "keyhash", "custom", "model", "provider", "agwnative", "agwbinding":
		return true
	}
	return false
}

// Only explicit managers can introduce new top-level CEL attributes.
func (a *API) managesMetadata(g grants, ns, user string) bool {
	return user != "" && (!a.Identity.fine || g.permits(virtualKeys, "manage", map[string][]string{"namespace": {ns}, "user": {user}}))
}

func promoteCustom(meta fields) bool {
	custom, _ := meta["custom"].(fields)
	changed := false
	for name, v := range custom {
		if _, exists := meta[name]; exists || reservedKeyField(name) || name == "user" || name == "group" {
			continue
		}
		meta[name] = v
		changed = true
	}
	return changed
}

// Re-read the validated entry with UseNumber to preserve numeric custom values.
func upgradeKey(text string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return "", err
	}
	var record fields
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&record); err != nil {
		return "", err
	}
	meta, _ := record["metadata"].(fields)
	if !promoteCustom(meta) {
		return text, nil
	}
	encoded, err := json.Marshal(record)
	return base64.StdEncoding.EncodeToString(encoded), err
}

// Do not serialize the Secret, key material or untyped nested metadata to the UI.
func keyMetadata(o *object, id string, encoded any) (map[string]string, bool) {
	text, _ := encoded.(string)
	data, err := base64.StdEncoding.DecodeString(text)
	var entry struct {
		Key      string `json:"key"`
		Hash     string `json:"keyHash"`
		Metadata fields `json:"metadata"`
	}
	if err != nil {
		return nil, false
	}
	issues, err := kjson.UnmarshalStrict(data, &entry)
	if err != nil || len(issues) > 0 || (entry.Key == "") == (entry.Hash == "") || entry.Metadata["id"] != id {
		return nil, false
	}
	// External sets can also repeat the credential in an ID or a metadata name.
	material := entry.Key + entry.Hash // exactly one is present
	if strings.Contains(id, material) || strings.Contains(o.GetName(), material) || strings.Contains(o.GetNamespace(), material) {
		return nil, false
	}
	out := map[string]string{}
	for field, raw := range entry.Metadata {
		if v, ok := raw.(string); ok && !reservedKeyField(field) && !strings.Contains(field, material) && !strings.Contains(v, material) {
			out[field] = v
		}
	}
	return out, promoteCustom(entry.Metadata)
}

func (a *API) listVirtualKeys(ctx context.Context, w http.ResponseWriter, g grants) {
	lists, partial := a.scopedLists(ctx, secrets, a.Identity.namespaces, metav1.ListOptions{LabelSelector: keySetLabel})
	if len(lists) == 0 {
		http.Error(w, "Key sets unavailable", 503)
		return
	}
	rows := []fields{}
	for _, list := range lists {
		for i := range list.Items {
			o := &list.Items[i]
			if !keySet(o) {
				continue
			}
			ns := o.GetNamespace()
			data, _ := o.Object["data"].(fields)
			for id, encoded := range data {
				meta, legacy := keyMetadata(o, id, encoded)
				if !a.permitsKey(g, "view", ns, meta["user"]) {
					continue
				}
				editable := !a.DisableCostWrites && writableSet(o) && a.permitsKey(g, "manage", ns, meta["user"])
				rows = append(rows, fields{
					"namespace": ns, "keySet": o.GetName(), "id": id, "metadata": meta, "legacy": legacy,
					"resourceVersion": o.GetResourceVersion(),
					"editable":        editable, "upgradable": legacy && editable && a.managesMetadata(g, ns, meta["user"]),
				})
			}
		}
	}
	respond(w, fields{"items": rows, "cluster": a.Identity.cluster, "partial": partial || a.partialGrants, "writable": !a.DisableCostWrites && a.Identity.cluster != "", "user": a.caller.user, "fine": a.Identity.fine})
}

func (a *API) virtualKeyRequest(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	deny := func() { http.Error(w, "Key unavailable", 403) }
	if !a.keyAccess() {
		deny()
		return
	}
	var g grants
	if a.Identity.fine {
		var err error
		g, err = a.routeGrants()
		if err != nil {
			deny()
			return
		}
	}
	if r.Method == http.MethodGet {
		a.listVirtualKeys(ctx, w, g)
		return
	}
	create := r.Method == http.MethodPost
	upgrade := r.Method == http.MethodPatch
	if !create && !upgrade && r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", 405)
		return
	}
	if a.DisableCostWrites {
		deny()
		return
	}
	var change keyChange
	limit := int64(16384)
	if upgrade {
		limit = 1 << 20
	} // IDs for a full Secret, without the entries.
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	issues, err := kjson.UnmarshalStrict(raw, &change)
	ns, set, id := change.Namespace, change.KeySet, change.ID
	validTarget := len(change.IDs) == 0 && len(validation.IsConfigMapKey(id)) == 0
	if upgrade {
		validTarget = id == "" && len(change.IDs) > 0 && len(change.Metadata) == 0
	}
	if readErr != nil || err != nil || len(issues) != 0 || len(validation.IsDNS1123Label(ns)) > 0 || len(validation.IsDNS1123Subdomain(set)) > 0 || !validTarget {
		http.Error(w, "Invalid namespace, key set or key ID", 400)
		return
	}
	if (change.Actor != "" && change.Actor != a.caller.user) || change.Cluster == "" || change.Cluster != a.Identity.cluster || !(slices.Contains(a.Identity.namespaces, metav1.NamespaceAll) || slices.Contains(a.Identity.namespaces, ns)) {
		deny()
		return
	}
	meta := change.Metadata
	if create {
		if !a.permitsKey(g, "manage", ns, meta["user"]) || meta["group"] == "" {
			deny()
			return
		}
		for field, v := range meta {
			if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v || strings.TrimSpace(field) == "" || strings.TrimSpace(field) != field || reservedKeyField(field) {
				http.Error(w, "Invalid attribution metadata", 422)
				return
			}
		}
		if !a.managesMetadata(g, ns, meta["user"]) {
			// A self-issued credential cannot assert arbitrary CEL authorization
			// claims or borrow a cluster-wide role via another set's virtualKey.
			actor := a.caller.actor
			if actor.issuer == "" || actor.sub == "" || len(meta) != 2 || !slices.Contains(a.caller.groups, meta["group"]) {
				deny()
				return
			}
			scope, _ := json.Marshal([]string{actor.issuer, actor.sub, a.caller.user, ns, set})
			id = fmt.Sprintf("self-%.16x-%s", sha256.Sum256(scope), id)
			if len(validation.IsConfigMapKey(id)) > 0 {
				http.Error(w, "Key ID too long", 400)
				return
			}
		} else if strings.HasPrefix(id, "self-") {
			http.Error(w, "Reserved key ID prefix", 422)
			return
		}
	} else if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") == "" {
		http.Error(w, "Expected key set version", 428)
		return
	}
	conflict := func() { http.Error(w, "Key set unavailable or changed", 409) }
	cli := a.Client.Resource(secrets).Namespace(ns)
	o, err := cli.Get(ctx, set, metav1.GetOptions{})
	fresh := apierrors.IsNotFound(err)
	if fresh && create && len(validation.IsValidLabelValue(set)) == 0 {
		o = &object{Object: fields{"apiVersion": "v1", "kind": "Secret", "metadata": fields{"name": set, "namespace": ns, "labels": fields{keySetLabel: set}}, "type": "Opaque"}}
	} else if err != nil || !writableSet(o) {
		conflict()
		return
	}
	data, _ := o.Object["data"].(fields)
	var key string
	if upgrade {
		if r.Header.Get("If-Match") != o.GetResourceVersion() {
			conflict()
			return
		}
		changed := false
		seen := map[string]bool{}
		for _, name := range change.IDs {
			if seen[name] {
				continue
			}
			seen[name] = true
			current, legacy := keyMetadata(o, name, data[name])
			user := current["user"]
			if !a.managesMetadata(g, ns, user) || !a.permitsKey(g, "view", ns, user) {
				deny()
				return
			}
			if !legacy {
				continue
			}
			next, err := upgradeKey(data[name].(string))
			if err != nil {
				conflict()
				return
			}
			data[name] = next
			changed = true
		}
		if !changed {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	} else if create {
		if _, exists := data[id]; exists {
			conflict()
			return
		}
		// Do not adopt arbitrary Secrets or add an ambiguous duplicate metadata.id.
		for name, value := range data {
			if parsed, _ := keyMetadata(o, name, value); parsed == nil {
				conflict()
				return
			}
		}
		key = rand.Text()
		meta["id"] = id
		encoded, _ := json.Marshal(fields{"key": key, "metadata": meta})
		if data == nil {
			data = fields{}
			o.Object["data"] = data
		}
		data[id] = base64.StdEncoding.EncodeToString(encoded)
	} else {
		current, _ := keyMetadata(o, id, data[id])
		if !a.permitsKey(g, "manage", ns, current["user"]) {
			deny()
			return
		}
		if r.Header.Get("If-Match") != o.GetResourceVersion() {
			conflict()
			return
		}
		delete(data, id)
	}
	if fresh {
		_, err = cli.Create(ctx, o, metav1.CreateOptions{})
	} else {
		_, err = cli.Update(ctx, o, metav1.UpdateOptions{})
	}
	if err != nil {
		conflict()
		return
	}
	if create {
		respond(w, fields{"key": key, "id": id})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
