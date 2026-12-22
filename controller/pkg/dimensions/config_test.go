package dimensions

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDimensions(t *testing.T) {
	for _, raw := range []string{"", "{}", "null", "hierarchy: bad", "attributes: [{id: name, expression: true}]", "attributes: [{id: name, id: team, expression: jwt.team}]", "hierarchy: []\nother: []"} {
		_, err := Parse(raw)
		require.Error(t, err, raw)
	}
	for _, tc := range []struct{ id, expr, want string }{
		{"model", "jwt.model", "built-in"}, {"provider", "jwt.provider", "built-in"},
		{" user", "jwt.user", "invalid budget"}, {"", "jwt.user", "invalid budget"},
		{"user", "jwt.name", "duplicate"}, {"team", "(", "invalid CEL"}, {"team", "", "invalid CEL"},
	} {
		c := Config{Hierarchy: []Dimension{{ID: "user", Expression: "jwt.sub"}}, Attributes: []Dimension{{ID: tc.id, Expression: tc.expr}}}
		_, err := c.Expressions()
		require.ErrorContains(t, err, tc.want)
	}
}
