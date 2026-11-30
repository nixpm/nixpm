package manifest

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Document is a lightweight, zero-dependency TOML representation supporting
// sections ([a], [a.b]), key-value pairs (strings, bools, ints, string arrays,
// and inline tables { k = "v", ... }), and comments (# ...).
type Document struct {
	Sections map[string]map[string]any
	Order    []string
}

func NewDocument() *Document {
	return &Document{
		Sections: make(map[string]map[string]any),
	}
}

func (d *Document) EnsureSection(name string) map[string]any {
	if s, ok := d.Sections[name]; ok {
		return s
	}
	s := make(map[string]any)
	d.Sections[name] = s
	d.Order = append(d.Order, name)
	return s
}

func ParseTOML(input string) (*Document, error) {
	doc := NewDocument()
	currentSection := ""
	lines := strings.Split(input, "\n")

	for idx, rawLine := range lines {
		lineNo := idx + 1
		line := strings.TrimSpace(stripComment(rawLine))
		if line == "" {
			continue
		}

		// Section header: [section] or [a.b]
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return nil, fmt.Errorf("toml line %d: unclosed section header %q", lineNo, line)
			}
			sec := strings.TrimSpace(line[1 : len(line)-1])
			if sec == "" {
				return nil, fmt.Errorf("toml line %d: empty section name", lineNo)
			}
			currentSection = sec
			doc.EnsureSection(currentSection)
			continue
		}

		// Key = Value
		eq := findTopLevelChar(line, '=')
		if eq < 0 {
			return nil, fmt.Errorf("toml line %d: expected key = value, got %q", lineNo, line)
		}
		rawKey := strings.TrimSpace(line[:eq])
		rawVal := strings.TrimSpace(line[eq+1:])
		key, err := parseKey(rawKey)
		if err != nil {
			return nil, fmt.Errorf("toml line %d: %w", lineNo, err)
		}
		val, err := parseValue(rawVal)
		if err != nil {
			return nil, fmt.Errorf("toml line %d: key %q: %w", lineNo, key, err)
		}
		sec := doc.EnsureSection(currentSection)
		sec[key] = val
	}

	return doc, nil
}

func stripComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '#' && !inSingle && !inDouble {
			return line[:i]
		}
	}
	return line
}

func findTopLevelChar(s string, target byte) int {
	inSingle := false
	inDouble := false
	escaped := false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if !inSingle && !inDouble {
			if c == '[' || c == '{' {
				depth++
			} else if c == ']' || c == '}' {
				depth--
			} else if c == target && depth == 0 {
				return i
			}
		}
	}
	return -1
}

func parseKey(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("empty key")
	}
	if strings.HasPrefix(raw, "\"") && strings.HasSuffix(raw, "\"") {
		return strconv.Unquote(raw)
	}
	if strings.HasPrefix(raw, "'") && strings.HasSuffix(raw, "'") {
		return raw[1 : len(raw)-1], nil
	}
	return raw, nil
}

func parseValue(raw string) (any, error) {
	if raw == "" {
		return nil, fmt.Errorf("empty value")
	}
	if raw == "true" {
		return true, nil
	}
	if raw == "false" {
		return false, nil
	}
	if strings.HasPrefix(raw, "\"") && strings.HasSuffix(raw, "\"") {
		return strconv.Unquote(raw)
	}
	if strings.HasPrefix(raw, "'") && strings.HasSuffix(raw, "'") {
		return raw[1 : len(raw)-1], nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := strings.TrimSpace(raw[1 : len(raw)-1])
		if inner == "" {
			return []string{}, nil
		}
		parts := splitTopLevel(inner, ',')
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			v, err := parseValue(p)
			if err != nil {
				return nil, err
			}
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("array elements must be strings, got %T", v)
			}
			out = append(out, s)
		}
		return out, nil
	}
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		inner := strings.TrimSpace(raw[1 : len(raw)-1])
		m := make(map[string]any)
		if inner == "" {
			return m, nil
		}
		parts := splitTopLevel(inner, ',')
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			eq := findTopLevelChar(p, '=')
			if eq < 0 {
				return nil, fmt.Errorf("invalid inline table entry %q", p)
			}
			k, err := parseKey(strings.TrimSpace(p[:eq]))
			if err != nil {
				return nil, err
			}
			v, err := parseValue(strings.TrimSpace(p[eq+1:]))
			if err != nil {
				return nil, err
			}
			m[k] = v
		}
		return m, nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n, nil
	}
	return nil, fmt.Errorf("unsupported TOML value %q", raw)
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	inSingle := false
	inDouble := false
	escaped := false
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
		} else if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if !inSingle && !inDouble {
			if c == '[' || c == '{' {
				depth++
			} else if c == ']' || c == '}' {
				depth--
			} else if c == sep && depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func formatKey(k string) string {
	for _, r := range k {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return strconv.Quote(k)
		}
	}
	return k
}

func formatValue(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case []string:
		if len(x) == 0 {
			return "[]"
		}
		quoted := make([]string, len(x))
		for i, s := range x {
			quoted[i] = strconv.Quote(s)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", formatKey(k), formatValue(x[k])))
		}
		return "{ " + strings.Join(parts, ", ") + " }"
	default:
		return strconv.Quote(fmt.Sprintf("%v", v))
	}
}
