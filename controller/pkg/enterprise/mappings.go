package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5/pgconn"
	kjson "sigs.k8s.io/json"
)

type mappingChange struct {
	Actor        string          `json:"actor"`
	Cluster      string          `json:"cluster"`
	Organization string          `json:"organization"`
	Workspace    string          `json:"workspace"`
	UIDs         []string        `json:"uids"`
	Release      bool            `json:"release"`
	Dimension    *string         `json:"dimension"`
	Subject      *string         `json:"subject"`
	Until        *int64          `json:"until"`
	Confirmed    json.RawMessage `json:"confirmed"`
}

func (a API) mappingsEnabled() bool {
	return a.Mappings != nil && a.Identity != nil && a.CostManagement && a.caller.actor.sub != "" && a.caller.coarse(true, false) != nil
}

func (a API) mappings(ctx context.Context, w http.ResponseWriter, r *http.Request, allowed permissionCheck) {
	if !a.mappingsEnabled() {
		http.NotFound(w, r)
		return
	}
	write := r.Method == http.MethodPost
	if (!write && r.Method != http.MethodGet) || r.URL.RawQuery != "" {
		http.Error(w, "Expected GET or POST without filters", 400)
		return
	}
	actor, cluster := a.caller.actor, a.Identity.cluster
	editable := !a.DisableCostWrites && slices.Contains(a.caller.roles, "global.Admin")
	var change mappingChange
	if write {
		if !editable {
			http.Error(w, "Access denied", 403)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		problems, decode := kjson.UnmarshalStrict(raw, &change)
		if err != nil || decode != nil || len(problems) > 0 || len(change.UIDs) == 0 || len(change.UIDs) > 100 || change.Release != (change.Dimension == nil) {
			http.Error(w, "Invalid change", 400)
			return
		}
		if change.Actor != actor.sub || change.Cluster != cluster {
			http.Error(w, "Session changed. Refresh before saving.", 412)
			return
		}
	}
	unavailable := func() { http.Error(w, "Resource mappings unavailable", 503) }
	tx, err := a.Mappings.Begin(ctx)
	if err != nil {
		unavailable()
		return
	}
	defer tx.Rollback(ctx)
	var page struct {
		Workspaces []fields `json:"workspaces"`
		Resources  []fields `json:"resources"`
	}
	var data []byte
	err = tx.QueryRow(ctx, "SELECT agw_directory_mapping_page(current_schema(),$1,$2,$3,$4,$5)", actor.issuer, actor.sub, actor.issuedAt, cluster, write).Scan(&data)
	if err != nil {
		unavailable()
		return
	}
	if data == nil {
		http.Error(w, "Organization administrator required", 403)
		return
	}
	if err := json.Unmarshal(data, &page); err != nil {
		unavailable()
		return
	}
	scope := a.Identity.namespaces
	page.Resources = slices.DeleteFunc(page.Resources, func(row fields) bool {
		ns := value(row, "namespace")
		return !(slices.Contains(scope, "") || slices.Contains(scope, ns)) ||
			(a.routeGrants != nil && !allowed("traffic.route", "get", ns+"/"+value(row, "name")))
	})
	if !write {
		respond(w, fields{"actor": actor.sub, "cluster": cluster, "editable": editable, "resources": page.Resources, "workspaces": page.Workspaces})
		return
	}
	visible := make(map[string]bool, len(page.Resources))
	for _, row := range page.Resources {
		visible[value(row, "uid")] = true
	}
	if !slices.ContainsFunc(page.Workspaces, func(s fields) bool {
		return value(s, "organization") == change.Organization && value(s, "id") == change.Workspace
	}) || slices.ContainsFunc(change.UIDs, func(uid string) bool {
		return !visible[uid]
	}) {
		http.Error(w, "Resource or workspace unavailable", 403)
		return
	}
	var result []byte
	err = tx.QueryRow(ctx, "SELECT agw_directory_map(current_schema(),$1,$2,$3,$4,$5,$6,$7,$8)",
		change.Organization, change.Workspace, cluster, change.UIDs, change.Dimension, change.Subject, change.Until, change.Confirmed).Scan(&result)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "40001" || pg.Code == "P0001") {
		http.Error(w, "Mapping changed or invalid. Refresh and preview again.", 409)
		return
	}
	if err != nil || tx.Commit(ctx) != nil {
		unavailable()
		return
	}
	respond(w, json.RawMessage(result))
}
