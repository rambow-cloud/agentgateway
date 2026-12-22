package plugins

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/google/cel-go/common/ast"
	"istio.io/istio/pkg/kube/controllers"
	"istio.io/istio/pkg/kube/kclient"
	"istio.io/istio/pkg/kube/krt"
	"istio.io/istio/pkg/kube/kubetypes"
	"istio.io/istio/pkg/ptr"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/agentgateway/agentgateway/api"
	agw "github.com/agentgateway/agentgateway/controller/api/v1alpha1/agentgateway"
	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

type nativeObject = unstructured.Unstructured

var nativeGV = schema.GroupVersion{Group: "enterpriseagentgateway.solo.io", Version: "v1alpha1"}

const nativePolicyKind = "EnterpriseAgentgatewayPolicy"

// Reuse the existing target resolution and xDS path, without persisting
// intermediate policies or copying identities into tenant namespaces.
func NewTrafficRolePlugin(c *AgwCollections) AgwPlugin {
	watch := func(resource string, filter kclient.Filter) krt.Collection[*nativeObject] {
		inf := kclient.NewDelayedInformer[*nativeObject](c.Client, nativeGV.WithResource(resource), kubetypes.DynamicInformer, filter)
		return krt.WrapClient(inf, c.KrtOpts.ToOptions("informer/"+resource)...)
	}
	policies := watch("enterpriseagentgatewaypolicies", kclient.Filter{ObjectFilter: c.Client.ObjectFilter()})
	bindings := watch("enterpriseagentgatewayrolebindings", kclient.Filter{})
	byRole := krt.NewIndex(bindings, "traffic-roles", func(b *nativeObject) []string {
		roles, _, _ := unstructured.NestedStringSlice(b.Object, "spec", "roles")
		return roles
	})
	config := krt.WrapClient(kclient.NewFiltered[*core.ConfigMap](c.Client, kclient.Filter{Namespace: c.SystemNamespace, FieldSelector: fields.OneTermEqualSelector("metadata.name", dimensions.Name).String()}), c.KrtOpts.ToOptions("informer/TrafficRoleDimensions")...)
	c.trafficRoles = func(ctx krt.HandlerContext, requested roleReferences) *api.TrafficRoleBindings {
		var snapshot *api.TrafficRoleBindings
		if requested.dynamic || len(requested.names) > 0 {
			cm := ptr.Flatten(krt.FetchOne(ctx, config, krt.FilterKey(c.SystemNamespace+"/"+dimensions.Name)))
			var matching []*nativeObject
			if requested.dynamic {
				matching = krt.Fetch(ctx, bindings)
			} else {
				seen := sets.New[string]()
				for role := range requested.names {
					for _, binding := range byRole.Fetch(ctx, role) {
						if !seen.Has(binding.GetName()) {
							seen.Insert(binding.GetName())
							matching = append(matching, binding)
						}
					}
				}
			}
			snapshot = trafficSnapshot(cm, matching, requested)
		}
		return snapshot
	}
	build := func(input PolicyPluginInput) (krt.StatusCollection[controllers.Object, any], krt.Collection[AgwPolicy]) {
		return nil, krt.NewManyCollection(policies, func(ctx krt.HandlerContext, raw *nativeObject) []AgwPolicy {
			policy, requested := rolePolicy(raw)
			if policy == nil {
				return nil
			}
			_, out := TranslateAgentgatewayPolicy(ctx, policy, c, input.References, input.Grants, nil, nil, nil)
			if len(out) == 0 {
				return nil
			}
			snapshot := c.trafficRoles(ctx, requested)
			for _, item := range out {
				p := item.Policy
				// Route attachments can share the same policy pointer.
				if p.Name.Kind == nativePolicyKind && strings.HasPrefix(p.Key, "enterprise/") {
					continue
				}
				p.Key = "enterprise/" + p.Key
				p.Name.Kind = nativePolicyKind
				if r := p.GetTraffic().GetAuthorization(); r != nil {
					r.RoleBindings = snapshot
				}
				if r := p.GetBackend().GetAuthorization(); r != nil {
					r.RoleBindings = snapshot
				}
				if r := p.GetBackend().GetMcpAuthorization(); r != nil {
					r.RoleBindings = snapshot
				}
			}
			return out
		}, c.KrtOpts.ToOptions("policies/TrafficRoles")...)
	}
	return AgwPlugin{ContributesPolicies: map[schema.GroupKind]PolicyPlugin{nativeGV.WithKind(nativePolicyKind).GroupKind(): {Build: build}}}
}

type roleLookup func(krt.HandlerContext, roleReferences) *api.TrafficRoleBindings

type roleReferences struct {
	names   sets.Set[string]
	dynamic bool
}

func roleCall(expr ast.Expr) bool {
	if expr.Kind() != ast.CallKind {
		return false
	}
	call := expr.AsCall()
	return call.FunctionName() == "has_role" && call.IsMemberFunction() && call.Target().Kind() == ast.IdentKind && call.Target().AsIdent() == "ent"
}

// Track literal ent.has_role arguments separately from computed expressions.
// A quoted "*" is just a role name, never a request for the full catalog.
func (refs *roleReferences) inspect(expr ast.Expr) {
	if !roleCall(expr) {
		return
	}
	call := expr.AsCall()
	for _, arg := range call.Args() {
		if arg.Kind() != ast.LiteralKind {
			refs.dynamic = true
			continue
		}
		if name, ok := arg.AsLiteral().Value().(string); ok {
			refs.names.Insert(name)
		}
	}
}

// Combine roles with each CEL expression before translating the common policy.
func (requested *roleReferences) project(auth map[string]any) {
	roles, _, _ := unstructured.NestedStringSlice(auth, "roles", "anyOf")
	exprs, _, _ := unstructured.NestedStringSlice(auth, "policy", "matchExpressions")
	invalid := false
	for _, expr := range exprs {
		// Check the original before wrapping. A stray closing parenthesis
		// must not turn into an alternative to the generated role check.
		parsed, issues := celEnv.Parse(expr)
		if issues.Err() != nil {
			invalid = true
			continue
		}
		ast.PreOrderVisit(parsed.NativeRep().Expr(), ast.NewExprVisitor(requested.inspect))
	}
	if len(roles) > 0 {
		requested.names.Insert(roles...)
		for i, name := range roles {
			roles[i] = strconv.Quote(name)
		}
		check := "ent.has_role(" + strings.Join(roles, ",") + ")"
		if len(exprs) == 0 {
			exprs = []string{check}
		} else {
			for i, expr := range exprs {
				exprs[i] = check + " && (" + expr + "\n)"
			}
		}
	}
	if invalid || len(exprs) == 0 {
		auth["action"] = "Deny"
		exprs = []string{"true"}
	}
	delete(auth, "roles")
	_ = unstructured.SetNestedStringSlice(auth, exprs, "policy", "matchExpressions")
}

// Project only authorization fields. Other policy sections have independent
// translators and must not be interpreted as OSS fields by coincidence.
func rolePolicy(raw *nativeObject) (*agw.AgentgatewayPolicy, roleReferences) {
	if raw.GetDeletionTimestamp() != nil {
		return nil, roleReferences{}
	}
	spec, _, _ := unstructured.NestedMap(raw.Object, "spec")
	projected := map[string]any{}
	for _, key := range []string{"targetRefs", "targetSelectors", "strategy"} {
		if v, ok := spec[key]; ok {
			projected[key] = v
		}
	}
	requested := roleReferences{names: sets.New[string]()}
	found := false
	for _, path := range [][]string{{"traffic", "authorization"}, {"backend", "authorization"}, {"backend", "mcp", "authorization"}} {
		auth, ok, _ := unstructured.NestedMap(spec, path...)
		if !ok {
			continue
		}
		found = true
		requested.project(auth)
		_ = unstructured.SetNestedMap(projected, auth, path...)
	}
	if !found {
		return nil, roleReferences{}
	}
	if phase, ok, _ := unstructured.NestedString(spec, "traffic", "phase"); ok && projected["traffic"] != nil {
		_ = unstructured.SetNestedField(projected, phase, "traffic", "phase")
	}
	return projectedPolicy(raw, projected), requested
}

func projectedPolicy(raw *nativeObject, projected map[string]any) *agw.AgentgatewayPolicy {
	p := &agw.AgentgatewayPolicy{}
	p.Name, p.Namespace, p.Generation, p.CreationTimestamp = raw.GetName(), raw.GetNamespace(), raw.GetGeneration(), raw.GetCreationTimestamp()
	data, err := json.Marshal(projected)
	if err != nil || json.Unmarshal(data, &p.Spec) != nil {
		return nil
	}
	return p
}

func trafficSnapshot(cm *core.ConfigMap, bindings []*nativeObject, requested roleReferences) *api.TrafficRoleBindings {
	out := &api.TrafficRoleBindings{Expressions: map[string]string{}}
	if cm == nil || cm.DeletionTimestamp != nil {
		return out
	}
	config, err := dimensions.Parse(cm.Data[dimensions.Key])
	if err != nil {
		return out
	}
	if _, err = config.Expressions(); err != nil {
		return out
	}
	expressions := map[string]string{}
	for _, d := range slices.Concat(config.Hierarchy, config.Attributes) {
		expressions[d.ID] = d.Expression
	}
	bindings = slices.Clone(bindings)
	slices.SortFunc(bindings, func(a, b *nativeObject) int { return strings.Compare(a.GetName(), b.GetName()) })
	for _, binding := range bindings {
		if binding.GetDeletionTimestamp() != nil {
			continue
		}
		roles, _, _ := unstructured.NestedStringSlice(binding.Object, "spec", "roles")
		if !requested.dynamic {
			roles = slices.DeleteFunc(roles, func(role string) bool { return !requested.names.Has(role) })
		}
		if len(roles) == 0 {
			continue
		}
		grant := &api.TrafficRoleBindings_Binding{Roles: roles}
		subjects, _, _ := unstructured.NestedSlice(binding.Object, "spec", "subjects")
		for _, subject := range subjects {
			fields, _ := subject.(map[string]any)
			dims, _, _ := unstructured.NestedMap(fields, "dimensions")
			values := map[string]*api.TrafficRoleBindings_Values{}
			for id := range dims {
				match, _, _ := unstructured.NestedStringSlice(dims, id)
				if _, ok := expressions[id]; !ok || len(match) == 0 {
					break
				}
				values[id] = &api.TrafficRoleBindings_Values{Values: match}
			}
			if len(values) == 0 || len(values) != len(dims) {
				continue
			}
			for id := range values {
				out.Expressions[id] = expressions[id]
			}
			grant.Subjects = append(grant.Subjects, &api.TrafficRoleBindings_Subject{Dimensions: values})
		}
		if len(grant.Subjects) > 0 {
			out.Bindings = append(out.Bindings, grant)
		}
	}
	return out
}
