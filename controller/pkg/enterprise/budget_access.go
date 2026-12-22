package enterprise

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

var enterpriseBudgets = schema.GroupVersionResource{Group: "enterpriseagentgateway.solo.io", Version: "v1alpha1", Resource: "enterpriseagentgatewaybudgets"}

// Each subject must match independently. Never combine user, group or
// constraints from different entries in the same budget.
func (s subject) matchesBudget(sub fields) bool {
	user, u := sub["user"]
	group, g := sub["group"]
	name, _ := group.(string)
	return s.user != "" && (u || g) && (!u || user == s.user) && (!g || name != "" && slices.Contains(s.groups, name))
}

type budgetAccess struct {
	caller subject
	grants grants
	fine   bool
	writes bool
}

func (b budgetAccess) entry(ns, name string, entry fields) (visible, whole, manage bool) {
	if !b.fine {
		coarse := b.caller.coarse(true, b.writes)
		return coarse != nil, coarse != nil, coarse != nil && coarse("budgets", "create", "")
	}
	sub, _ := entry["subject"].(fields)
	owned := b.caller.matchesBudget(sub)
	facts := map[string][]string{"namespace": {ns}, "name": {name}}
	for key, v := range sub {
		if text, ok := v.(string); ok {
			facts["subject."+key] = []string{text}
		}
	}
	whole = owned || b.grants.permits(budgets, "view", facts)
	manage = b.writes && b.grants.permits(budgets, "manage", facts)
	facts["budgetResourceName"] = facts["name"]
	facts["name"] = []string{value(entry, "name")}
	visible = owned || b.grants.permits(budgetEntries, "view", facts)
	return visible, whole && visible, manage && visible
}

func (b budgetAccess) project(o *object) fields {
	spec, _ := o.Object["spec"].(fields)
	entries := objects(spec, "budgets")
	items := make([]fields, 0, len(entries))
	complete, manage := true, true
	for _, entry := range entries {
		visible, whole, write := b.entry(o.GetNamespace(), o.GetName(), entry)
		complete = complete && whole
		manage = manage && write
		if visible {
			items = append(items, maps.Clone(entry))
		}
	}
	if len(items) == 0 {
		return nil
	}
	row := fields{
		"kind": "llm.budget", "id": o.GetName(), "namespace": o.GetNamespace(),
		"source": "managed", "partial": !complete, "value": fields{"budgets": items},
	}
	// Only expose current, non-sensitive status. Partial readers must not
	// infer validation failures from entries they cannot see.
	if complete {
		projectBudgetStatus(row, o, items)
	}
	// Notification channels can contain credentials. Do not expose raw webhook
	// URLs, bodies or headers to viewers, even for a self-assigned entry.
	if manage && editable(o) {
		row["resourceVersion"] = o.GetResourceVersion()
		row["uid"] = string(o.GetUID())
		row["editable"] = true
	} else {
		for _, entry := range items {
			delete(entry, "notifications")
		}
	}
	return row
}

func (a *API) budgetAccess(ctx context.Context) (budgetAccess, error) {
	access := budgetAccess{caller: a.caller, fine: a.Identity.fine, writes: !a.DisableCostWrites}
	var err error
	if access.fine {
		access.grants, err = a.grantsFor(ctx, a.caller)
	}
	return access, err
}

func (a *API) listBudgets(ctx context.Context, w http.ResponseWriter, ns string) {
	if a.Identity == nil || !a.CostManagement || a.caller.user == "" {
		http.Error(w, "Resource unavailable", http.StatusForbidden)
		return
	}
	scope := a.Identity.namespaces
	if ns != "" {
		if len(validation.IsDNS1123Label(ns)) != 0 || !(slices.Contains(scope, metav1.NamespaceAll) || slices.Contains(scope, ns)) {
			http.Error(w, "Namespace unavailable", http.StatusForbidden)
			return
		}
		scope = []string{ns}
	}
	access, err := a.budgetAccess(ctx)
	if err != nil {
		http.Error(w, "Could not load management policies", http.StatusServiceUnavailable)
		return
	}
	lists, partial := a.scopedLists(ctx, enterpriseBudgets, scope, metav1.ListOptions{})
	if len(lists) == 0 {
		http.Error(w, "Could not load budgets", http.StatusServiceUnavailable)
		return
	}
	rows := []fields{}
	for _, list := range lists {
		for i := range list.Items {
			if row := access.project(&list.Items[i]); row != nil {
				row["cluster"] = a.Identity.cluster
				row["apiVersion"] = enterpriseBudgets.GroupVersion().String()
				row["resourceKind"] = "EnterpriseAgentgatewayBudget"
				rows = append(rows, row)
			}
		}
	}
	out := fields{"resources": rows, "partial": partial || a.partialGrants}
	if a.Usage != nil && addBudgetUsage(ctx, a.Usage, a.Identity.cluster, rows, time.Now()) != nil {
		out["usageUnavailable"] = true
	}
	respond(w, out)
}

// Build diagnostics only from data already visible in the spec. A raw condition
// message can contain URLs, credentials, or details of other tenants.
func projectBudgetStatus(row fields, o *object, items []fields) {
	status, _ := o.Object["status"].(fields)
	warnings := map[string][]string{}
	for _, c := range objects(status, "conditions") {
		if c["observedGeneration"] != o.GetGeneration() {
			continue
		}
		reason := value(c, "reason")
		switch c["type"] {
		case "Accepted":
			if reason != "PartiallyValid" {
				continue
			}
			row["partiallyValid"] = true
			for _, item := range items {
				if zone := value(item, "window", "timeZone"); zone != "" {
					if _, err := time.LoadLocation(zone); err != nil {
						name := value(item, "name")
						warnings[name] = append(warnings[name], "Unknown time zone · Using UTC")
					}
				}
			}
		case "Enforced":
			row["enforced"] = c["status"]
			if c["status"] != "False" {
				continue
			}
			row["reason"] = reason
			if reason != "EnforcementUnavailable" && reason != "InvalidDimensionExpression" {
				continue
			}
			message := value(c, "message")
			for _, item := range items {
				name := value(item, "name")
				if value(item, "window", "alignment") == "Calendar" && strings.Contains(message, "calendar-aligned windows are not supported by the rls budget backend") {
					warnings[name] = append(warnings[name], "Calendar window not enforced · Requires PostgreSQL")
				}
				subject, _ := item["subject"].(fields)
				for _, key := range slices.Sorted(maps.Keys(subject)) {
					switch {
					case strings.Contains(message, fmt.Sprintf("budget %q uses unknown dimension %q", name, key)):
						warnings[name] = append(warnings[name], "Unknown dimension: "+key)
					case strings.Contains(message, fmt.Sprintf("Budget entry %q dimension %q: invalid CEL syntax.", name, key)):
						warnings[name] = append(warnings[name], "Invalid CEL expression: "+key)
					}
				}
			}
		}
	}
	if len(warnings) > 0 {
		row["entryWarnings"] = warnings
	}
}
