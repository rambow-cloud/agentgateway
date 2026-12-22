# Check the documented bootstrap policy before switching modes and after reconciliation.
.apiVersion == "enterpriseagentgateway.solo.io/v1alpha1" and
.kind == "EnterpriseAgentgatewayRBACPolicy" and
.metadata.namespace == $ns and .metadata.name == "admins" and
.metadata.deletionTimestamp == null and
($group | test("\\S")) and
.spec.principals == [{"all":[{"attribute":"groups","values":[$group]}]}] and
.spec.grants == [{"name":"everything","resource":"agentgateway:*","accessLevel":"manage"}] and
($stage == "before" or
 ($stage == "ready" and
  (.metadata.generation as $gen |
   ($gen | type) == "number" and $gen > 0 and .status.observedGeneration == $gen and
   any(.status.conditions[]?; .type == "Accepted" and .status == "True" and .observedGeneration == $gen))))
