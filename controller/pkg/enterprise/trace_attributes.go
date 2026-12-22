package enterprise

import (
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
)

// Exact scalar and array paths from the enterprise metadata table.
// https://docs.solo.io/agentgateway/kubernetes/latest/documentation/install/ui/access-control/about/#visible-attributes
//
//go:embed trace_metadata.txt
var tracePaths string

const redactedTrace = "[redacted - permission denied]"

func traceMetadata(raw string) (map[string]bool, error) {
	var extra []string
	if raw != "" && json.Unmarshal([]byte(raw), &extra) != nil {
		return nil, errors.New("invalid trace metadata allowlist")
	}
	paths := map[string]bool{}
	for _, path := range append(strings.Fields(tracePaths), extra...) {
		if path == "" || strings.Contains(path, "*") {
			return nil, errors.New("expected exact trace attribute paths")
		}
		paths[path] = true
	}
	return paths, nil
}

func (a API) canReadTracePayloads() bool {
	if a.Identity == nil {
		return false
	}
	if !a.Identity.fine {
		return a.caller.coarse(false, false) != nil
	}
	if a.routeGrants == nil {
		return false
	}
	gs, err := a.routeGrants()
	return err == nil && gs.permits(tracePayloads, "view", nil)
}

// ClickHouse can return nested JSON or a Map with dotted keys. Project
// only leaves. Naming an object never gives access to its descendants.
func traceAttributes(attrs fields, metadata map[string]bool, payload bool) fields {
	visible := fields{}
	hidden := map[string]bool{}
	parents := map[string]bool{}
	var visit func(string, fields)
	visit = func(prefix string, attrs fields) {
		for name, v := range attrs {
			path := prefix + name
			if obj, ok := v.(fields); ok {
				visit(path+".", obj)
				continue
			}
			// Only decoded JSON leaves qualify. Never treat typed maps,
			// structs or raw JSON as allowlisted scalars.
			switch v.(type) {
			case nil, bool, string, float64, json.Number, []any:
			default:
				hidden[path] = true
				continue
			}
			if payload || metadata[path] {
				visible[path] = v
				if !payload {
					for p := path; p != "" && !parents[p]; p = traceParent(p) {
						parents[p] = true
					}
				}
			} else {
				hidden[path] = true
			}
		}
	}
	visit("", attrs)
	for path := range hidden {
		// Do not disclose nested argument names. Preserve visible siblings
		// and stop at the closest metadata boundary (e.g. mcp.tool).
		for p := traceParent(path); p != "" && !metadata[path] && !parents[p]; p = traceParent(p) {
			path = p
			if strings.Count(path, ".") <= 1 {
				break
			}
		}
		visible[path] = redactedTrace
	}
	return visible
}

func traceParent(path string) string {
	i := strings.LastIndexByte(path, '.')
	if i < 1 {
		return ""
	}
	return path[:i]
}
