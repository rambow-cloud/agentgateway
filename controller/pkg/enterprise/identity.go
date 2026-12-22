package enterprise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/ext"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type roleMapping struct {
	RoleMapper   string
	RoleMappings map[string]string
	DefaultRoles []string
}

type subject struct {
	actor  directoryActor
	user   string
	groups []string
	roles  []string
}

type Identity struct {
	traceMetadata          map[string]bool
	directory              *directoryGateway
	connectors             *connectorService
	controllerNamespace    string
	namespaces             []string
	fine                   bool
	cluster                string
	browser                *browserLogin
	verify                 *oidc.IDTokenVerifier
	audiences              []string
	userClaim, groupsClaim string
	mapping                roleMapping
	mapper                 cel.Program
}

func newIdentity(userClaim, groupsClaim string, mapping roleMapping) (*Identity, error) {
	if userClaim == "" || groupsClaim == "" {
		return nil, errors.New("both OIDC subject claims are required")
	}
	env, err := cel.NewEnv(ext.TwoVarComprehensions(),
		cel.Variable("claims", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("rolesMap", cel.MapType(cel.StringType, cel.StringType)))
	if err != nil {
		return nil, err
	}
	ast, issues := env.Compile(mapping.RoleMapper)
	if issues.Err() != nil {
		return nil, fmt.Errorf("roleMapper: %w", issues.Err())
	}
	if !cel.ListType(cel.StringType).IsAssignableType(ast.OutputType()) && ast.OutputType() != cel.DynType {
		return nil, errors.New("roleMapper must return a list of role names")
	}
	program, err := env.Program(ast, cel.CostLimit(100000))
	if err != nil {
		return nil, err
	}
	return &Identity{userClaim: userClaim, groupsClaim: groupsClaim, mapping: mapping, mapper: program}, nil
}

// LoadIdentity keeps TokenReview as a separate legacy mode. Once an external
// issuer is configured, a discovery or configuration error must stop startup.
func LoadIdentity(ctx context.Context, kube kubernetes.Interface, namespace string) (*Identity, error) {
	return loadIdentity(ctx, kube, namespace, "/usr/share/ui-backend/oidc-secret.txt", &http.Client{Timeout: 10 * time.Second})
}

func loadIdentity(ctx context.Context, kube kubernetes.Interface, namespace, secretFile string, client *http.Client) (*Identity, error) {
	issuer := os.Getenv("KAGENT_ENTERPRISE_UI_OIDC_ISSUER")
	enabled := os.Getenv("PRODUCT_AGENTGATEWAY_FEATURES_CONNECTORS_ENABLED") == "true"
	origin := os.Getenv("AGW_DIRECTORY_ORIGIN")
	if origin != "" && (issuer == "" || os.Getenv("AGW_DIRECTORY_URL") != "") {
		return nil, errors.New("directory gateway requires OIDC and cannot be combined with AGW_DIRECTORY_URL")
	}
	if issuer == "" {
		if enabled {
			return nil, errors.New("connectors require OIDC")
		}
		if os.Getenv("MANAGEMENT_RBAC_MODE") == "fine-grained" {
			return nil, errors.New("fine-grained authorization requires an OIDC issuer")
		}
		return nil, nil
	}
	mode := os.Getenv("MANAGEMENT_RBAC_MODE")
	if mode != "coarse" && mode != "fine-grained" {
		return nil, errors.New("unsupported OIDC authorization mode")
	}
	uiID := os.Getenv("KAGENT_ENTERPRISE_UI_OIDC_UI_CLIENT_ID")
	backendID := os.Getenv("KAGENT_ENTERPRISE_UI_OIDC_CLIENT_ID")
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || uiID == "" || backendID == "" {
		return nil, errors.New("OIDC requires an HTTPS issuer and both client IDs")
	}
	secret, err := os.ReadFile(secretFile)
	if err != nil || strings.TrimSpace(string(secret)) == "" {
		return nil, errors.New("missing OIDC backend client secret")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cm, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, os.Getenv("RBAC_CONFIG_MAP_NAME"), metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read OIDC role mapping: %w", err)
	}
	var mapping roleMapping
	if err := json.Unmarshal([]byte(cm.Data["config"]), &mapping); err != nil {
		return nil, fmt.Errorf("invalid OIDC role mapping: %w", err)
	}
	id, err := newIdentity(os.Getenv("MANAGEMENT_RBAC_USER_CLAIM"), os.Getenv("MANAGEMENT_RBAC_GROUPS_CLAIM"), mapping)
	if err != nil {
		return nil, err
	}
	id.namespaces, err = watchNamespaces(os.Getenv("WATCH_NAMESPACES"), namespace)
	if err != nil {
		return nil, err
	}
	id.fine = mode == "fine-grained"
	id.traceMetadata, err = traceMetadata(os.Getenv("MANAGEMENT_RBAC_TRACE_METADATA_ALLOWLIST"))
	if err != nil {
		return nil, err
	}
	id.controllerNamespace = os.Getenv("AGENTGATEWAY_NAMESPACE")
	if id.controllerNamespace == "" {
		id.controllerNamespace = namespace
	}
	if enabled {
		id.connectors, err = connectors(id.controllerNamespace)
		if err != nil {
			return nil, err
		}
	}
	if origin != "" {
		id.directory, err = newDirectoryGateway(origin)
		if err != nil {
			return nil, err
		}
	}
	id.cluster = os.Getenv("LOCAL_CLUSTER_NAME")
	if id.fine && id.cluster == "" {
		return nil, errors.New("missing local cluster name")
	}
	id.audiences = []string{uiID, backendID}
	if extra := os.Getenv("KAGENT_ENTERPRISE_UI_OIDC_AUDIENCE"); extra != "" {
		id.audiences = append(id.audiences, extra)
	}
	// Discovery and token endpoints must not forward credentials to other origins.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	// The chart accepts either client ID and an optional API audience.
	// Verify membership immediately after signature/issuer/expiry verification.
	id.verify = provider.VerifierContext(oidc.ClientContext(context.Background(), client), &oidc.Config{SkipClientIDCheck: true})
	id.browser, err = newBrowserLogin(provider, client, uiID, strings.Fields(os.Getenv("ADDITIONAL_OIDC_SCOPES")))
	return id, err
}

func (id *Identity) accessToken(ctx context.Context, raw string) (*oidc.IDToken, error) {
	token, err := id.verify.Verify(ctx, raw)
	if err != nil || token.Subject == "" || !slices.ContainsFunc(token.Audience, func(a string) bool { return slices.Contains(id.audiences, a) }) {
		return nil, errors.New("invalid OIDC token")
	}
	return token, nil
}

func (id *Identity) subjectFor(token *oidc.IDToken) (subject, error) {
	var claims map[string]any
	if err := token.Claims(&claims); err != nil {
		return subject{}, err
	}
	s, err := id.resolve(claims)
	s.actor = directoryActor{issuer: token.Issuer, sub: token.Subject, issuedAt: token.IssuedAt.Unix()}
	return s, err
}

func (id *Identity) resolve(claims map[string]any) (subject, error) {
	user, _ := claims[id.userClaim].(string)
	if strings.TrimSpace(user) == "" {
		return subject{}, errors.New("missing OIDC user")
	}
	s := subject{user: user}
	switch g := claims[id.groupsClaim].(type) {
	case nil:
	case string:
		s.groups = []string{g}
	case []any:
		for _, v := range g {
			group, ok := v.(string)
			if !ok {
				return subject{}, errors.New("invalid OIDC group")
			}
			s.groups = append(s.groups, group)
		}
	default:
		return subject{}, errors.New("invalid OIDC groups")
	}
	result, _, err := id.mapper.Eval(map[string]any{"claims": claims, "rolesMap": id.mapping.RoleMappings})
	if err != nil {
		return subject{}, errors.New("roleMapper evaluation failed")
	}
	values, err := result.ConvertToNative(reflect.TypeFor[[]string]())
	if err != nil {
		return subject{}, errors.New("invalid roleMapper result")
	}
	roles, ok := values.([]string)
	if !ok {
		return subject{}, errors.New("roleMapper must return a list of strings")
	}
	s.roles = append(slices.Clone(roles), id.mapping.DefaultRoles...)
	return s, nil
}

func (s subject) coarse(costs, writes bool) permissionCheck {
	admin := slices.Contains(s.roles, "global.Admin")
	writer := admin || slices.Contains(s.roles, "global.Writer")
	reader := writer || slices.Contains(s.roles, "global.Reader")
	if !reader {
		return nil
	}
	return func(kind, verb, _ string) bool {
		read := verb == "get" || verb == "list"
		switch kind {
		case "budgets":
			return costs && (read || (writes && writer && (verb == "create" || verb == "delete")))
		case "roles":
			return costs && admin && (read || (writes && (verb == "create" || verb == "delete")))
		case "policies":
			return read
		default:
			_, ok := inventory[kind]
			return ok && verb == "list"
		}
	}
}
