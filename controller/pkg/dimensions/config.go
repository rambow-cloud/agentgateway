// Package dimensions parses the control-plane ConfigMap shared by budgets and traffic roles.
package dimensions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/google/cel-go/cel"
	"sigs.k8s.io/yaml"
)

const (
	Name = "agentgateway-enterprise-budget-dimensions"
	Key  = "dimensions.yaml"
)

type Dimension struct {
	ID          string `json:"id"`
	Expression  string `json:"expression"`
	DisplayName string `json:"displayName,omitempty"`
}

type Config struct {
	Hierarchy  []Dimension `json:"hierarchy"`
	Attributes []Dimension `json:"attributes"`
}

func Parse(raw string) (Config, error) {
	var config *Config
	data, err := yaml.YAMLToJSONStrict([]byte(raw))
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", Key, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("%s: %w", Key, err)
	}
	if config == nil || (config.Hierarchy == nil && config.Attributes == nil) {
		return Config{}, fmt.Errorf("%s: expected hierarchy or attributes", Key)
	}
	return *config, nil
}

// Expressions returns defaults for config.standardAttributes. The Rust proxy
// type-checks gateway-specific functions, so only check CEL syntax here.
func (c Config) Expressions() (map[string]any, error) {
	env, err := cel.NewEnv(cel.OptionalTypes())
	if err != nil {
		return nil, err
	}
	out := make(map[string]any)
	for _, d := range slices.Concat(c.Hierarchy, c.Attributes) {
		id := d.ID
		key := strings.ReplaceAll(id, "$", "$$")
		switch {
		case id == "" || len(id) > 256 || strings.TrimSpace(id) != id || strings.IndexFunc(id, unicode.IsControl) >= 0:
			return nil, fmt.Errorf("invalid budget dimension id %q", id)
		case id == "model" || id == "provider":
			return nil, fmt.Errorf("built-in budget dimension %s", id)
		case out[key] != nil:
			return nil, fmt.Errorf("duplicate budget dimension %s", id)
		}
		if _, issues := env.Parse(d.Expression); issues.Err() != nil {
			return nil, fmt.Errorf("invalid CEL expression for budget dimension %s", id)
		}
		// The proxy expands environment references before parsing YAML.
		// Escape only the system defaults, never the Gateway's own config.
		out[key] = strings.ReplaceAll(d.Expression, "$", "$$")
	}
	return out, nil
}
