package enterprise

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/agentgateway/agentgateway/controller/pkg/dimensions"
)

func TestRoleCondition(t *testing.T) {
	role := contractSample(t, "role")
	subjects := objects(role.Object["spec"].(fields), "subjects")
	ids := sets.New("user", "group")
	subjects[1]["dimensions"] = fields{"user": []any{}}
	condition := roleAcceptance(role, ids)
	require.Equal(t, "PartiallyValid", condition.Reason)
	require.Equal(t, "subjects[1] has empty value lists for dimensions: user", condition.Message)
	subjects[0]["dimensions"] = fields{}
	require.Equal(t, "InvalidSubject", roleAcceptance(role, ids).Reason)
	subjects[0]["dimensions"] = fields{strings.Repeat("维", 12000): []any{"val"}}
	require.LessOrEqual(t, len(roleAcceptance(role, ids).Message), 32768)
}

func TestTrafficRoleWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	admin, cfg := contractServer(t)
	c, err := client.New(cfg, client.Options{})
	check(t, err)
	raw, err := os.ReadFile("../../../deploy/enterprise/role-controller.yaml")
	check(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(strings.ReplaceAll(string(raw), "namespace: agw-system", "namespace: "+systemNS)), 4096)
	for {
		resource := &object{}
		err := decoder.Decode(resource)
		if err == io.EOF {
			break
		}
		check(t, err)
		check(t, c.Create(ctx, resource, client.FieldValidation("Strict")))
	}
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + systemNS + ":agw-role-controller"}
	sa, err := dynamic.NewForConfig(cfg)
	check(t, err)
	for _, resource := range []dynamic.ResourceInterface{sa.Resource(configMaps).Namespace(systemNS), sa.Resource(secrets).Namespace(systemNS)} {
		_, err = resource.List(ctx, metav1.ListOptions{})
		require.True(t, apierrors.IsForbidden(err), "%v", err)
	}
	op := Operator{Client: sa, Namespace: systemNS}
	bindings := admin.Resource(trafficBindings)
	maps := admin.Resource(configMaps).Namespace(systemNS)
	role, err := bindings.Create(ctx, contractSample(t, "role"), metav1.CreateOptions{})
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- op.RunRoleController(ctx) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	wait := func(reason string, status metav1.ConditionStatus) *object {
		t.Helper()
		var got *object
		eventually(t, func() bool {
			var err error
			got, err = bindings.Get(ctx, role.GetName(), metav1.GetOptions{})
			check(t, err)
			s, err := statusOf(got)
			check(t, err)
			c := meta.FindStatusCondition(s.Conditions, "Accepted")
			return c != nil && c.Reason == reason && c.Status == status && c.ObservedGeneration == got.GetGeneration()
		})
		return got
	}
	wait("DimensionsConfigInvalid", metav1.ConditionFalse)
	// The binding names count even before dimensions become available.
	policies := admin.Resource(enterprisePolicies).Namespace("team-a")
	p := contractSample(t, "policy")
	p.SetNamespace("team-a")
	traffic := p.Object["spec"].(fields)["traffic"].(fields)
	traffic["authorization"] = fields{"roles": fields{"anyOf": []any{"ai-user", "ai-admin"}}}
	p, err = policies.Create(ctx, p, metav1.CreateOptions{FieldValidation: "Strict"})
	check(t, err)
	reference := func(reason string) *object {
		t.Helper()
		var got *object
		eventually(t, func() bool {
			got, err = policies.Get(ctx, p.GetName(), metav1.GetOptions{})
			check(t, err)
			status, _ := got.Object["status"].(fields)
			for _, parent := range objects(status, "ancestors") {
				for _, c := range objects(parent, "conditions") {
					if c["type"] == "AuthorizationValid" {
						require.NotContains(t, c["message"], "alice")
						return c["reason"] == reason && c["observedGeneration"] == got.GetGeneration()
					}
				}
			}
			return reason == ""
		})
		return got
	}
	reference("Valid")
	const group = `{id: group, expression: jwt.group}`
	const user = `{id: user, expression: jwt.sub}`
	cm, err := maps.Create(ctx, &object{Object: fields{"apiVersion": "v1", "kind": "ConfigMap", "metadata": fields{"name": dimensions.Name}, "data": fields{dimensions.Key: "hierarchy: [" + group + "]"}}}, metav1.CreateOptions{})
	check(t, err)
	got := wait("PartiallyValid", metav1.ConditionTrue)
	require.Contains(t, got.Object["status"].(fields)["conditions"].([]any)[0].(fields)["message"], "subjects[1] names unknown dimensions: user")
	update := func(raw string) {
		cm.Object["data"] = fields{dimensions.Key: raw}
		cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
		check(t, err)
	}
	update("hierarchy: [" + user + "]")
	wait("UnknownDimension", metav1.ConditionFalse)
	update("hierarchy: [{id: user, expression: 'jwt.'}]")
	wait("DimensionsConfigInvalid", metav1.ConditionFalse)
	update("hierarchy: [" + group + ", " + user + "]")
	got = wait("Valid", metav1.ConditionTrue)
	got.Object["spec"].(fields)["roles"] = []any{"ai-reader"}
	_, err = bindings.Update(ctx, got, metav1.UpdateOptions{})
	check(t, err)
	require.Equal(t, int64(2), wait("Valid", metav1.ConditionTrue).GetGeneration())
	reference("RoleNotBound")
	check(t, maps.Delete(ctx, dimensions.Name, metav1.DeleteOptions{}))
	wait("DimensionsConfigInvalid", metav1.ConditionFalse)
	check(t, bindings.Delete(ctx, role.GetName(), metav1.DeleteOptions{}))
	_, err = bindings.Create(ctx, contractSample(t, "role"), metav1.CreateOptions{})
	check(t, err)
	require.NotEqual(t, role.GetUID(), wait("DimensionsConfigInvalid", metav1.ConditionFalse).GetUID())
	p = reference("Valid")
	delete(p.Object["spec"].(fields)["traffic"].(fields), "authorization")
	_, err = policies.Update(ctx, p, metav1.UpdateOptions{})
	check(t, err)
	reference("")
}

func TestPolicyRoleReferences(t *testing.T) {
	p := contractSample(t, "policy")
	auth := fields{"roles": fields{"anyOf": []any{"read", "admin", "write"}}}
	p.Object["spec"].(fields)["backend"] = fields{"authorization": auth, "mcp": fields{"authorization": auth}}
	p.Object["spec"].(fields)["traffic"].(fields)["authorization"] = fields{"policy": fields{"matchExpressions": []any{"ent.has_role('unbound')"}}}
	foreign := fields{"controllerName": budgetController}
	p.Object["status"] = fields{"ancestors": []any{foreign}}
	bound := sets.New("read")
	next := roleReferenceStatus(p, bound)
	require.NotNil(t, next)
	parents := objects(next.Object["status"].(fields), "ancestors")
	require.Len(t, parents, 2)
	require.Equal(t, foreign, parents[0])
	condition := objects(parents[1], "conditions")[0]
	require.Equal(t, "False", condition["status"])
	require.Equal(t, "No role bindings grant roles: admin, write", condition["message"])
	require.Nil(t, roleReferenceStatus(next, bound))
	// A foreign writer can reorder entries without triggering an update loop.
	next.Object["status"].(fields)["ancestors"] = []any{parents[1], foreign}
	require.Nil(t, roleReferenceStatus(next, bound))
	delete(next.Object["spec"].(fields), "backend")
	require.Equal(t, []any{foreign}, roleReferenceStatus(next, bound).Object["status"].(fields)["ancestors"])
}
