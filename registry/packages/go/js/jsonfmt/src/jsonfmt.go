package jsonfmt

import (
	"encoding/json"

	"nixpm.dev/strutil"
)

// NormalizeKeys converts all top-level keys to snake_case via nixpm.dev/strutil.
func NormalizeKeys(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[strutil.CamelToSnake(k)] = v
	}
	return out
}

// CanonicalJSON encodes a map with snake_case keys as compact JSON.
func CanonicalJSON(m map[string]any) (string, error) {
	norm := NormalizeKeys(m)
	b, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
