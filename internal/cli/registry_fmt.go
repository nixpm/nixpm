package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// checkNoDuplicateJSONKeys performs a strict streaming token scan over JSON bytes
// and returns an error if any JSON object at any nesting depth contains duplicate keys.
func checkNoDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := scanJSONValueNoDup(dec, "$"); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("trailing tokens after JSON document")
	}
	return nil
}

func scanJSONValueNoDup(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return scanJSONTokenNoDup(dec, tok, path)
}

func scanJSONTokenNoDup(dec *json.Decoder, tok json.Token, path string) error {
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			kTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := kTok.(string)
			if !ok {
				return fmt.Errorf("%s: expected object key string", path)
			}
			if seen[key] {
				return fmt.Errorf("%s: duplicate JSON key %q", path, key)
			}
			seen[key] = true
			if err := scanJSONValueNoDup(dec, path+"."+key); err != nil {
				return err
			}
		}
		_, err := dec.Token() // consume '}'
		return err
	case '[':
		idx := 0
		for dec.More() {
			if err := scanJSONValueNoDup(dec, fmt.Sprintf("%s[%d]", path, idx)); err != nil {
				return err
			}
			idx++
		}
		_, err := dec.Token() // consume ']'
		return err
	}
	return nil
}

// marshalCompactNoEscape serializes v as compact JSON (no spaces, sorted map keys)
// with HTML escaping disabled so descriptions containing &, <, > stay readable for rg/grep.
func marshalCompactNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func marshalIndentNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// canonicalizeDepsList deduplicates and deterministically sorts a tuple's deps array
// (supporting both plain strings "foo" and [slot, alias] 2-element arrays).
func canonicalizeDepsList(raw any) []any {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return []any{}
	}
	type depItem struct {
		sortKey string
		val     any
	}
	seen := make(map[string]bool, len(items))
	out := make([]depItem, 0, len(items))
	for _, it := range items {
		switch v := it.(type) {
		case string:
			k := v + "\x00"
			if !seen[k] {
				seen[k] = true
				out = append(out, depItem{sortKey: k, val: v})
			}
		case []any:
			if len(v) == 2 {
				s0, ok0 := v[0].(string)
				s1, ok1 := v[1].(string)
				if ok0 && ok1 {
					if s0 == s1 {
						k := s0 + "\x00"
						if !seen[k] {
							seen[k] = true
							out = append(out, depItem{sortKey: k, val: s0})
						}
					} else {
						k := s0 + "\x00" + s1
						if !seen[k] {
							seen[k] = true
							out = append(out, depItem{sortKey: k, val: []string{s0, s1}})
						}
					}
					continue
				}
			}
			b, _ := marshalCompactNoEscape(v)
			k := string(b)
			if !seen[k] {
				seen[k] = true
				out = append(out, depItem{sortKey: k, val: v})
			}
		default:
			b, _ := marshalCompactNoEscape(v)
			k := string(b)
			if !seen[k] {
				seen[k] = true
				out = append(out, depItem{sortKey: k, val: v})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].sortKey < out[j].sortKey })
	res := make([]any, len(out))
	for i, d := range out {
		res[i] = d.val
	}
	return res
}

func sortUniqueStringsAny(raw any) any {
	items, ok := raw.([]any)
	if !ok {
		return raw
	}
	strs := make([]string, 0, len(items))
	for _, it := range items {
		s, ok := it.(string)
		if !ok {
			return raw
		}
		strs = append(strs, s)
	}
	sort.Strings(strs)
	uniq := make([]string, 0, len(strs))
	for _, s := range strs {
		if len(uniq) == 0 || uniq[len(uniq)-1] != s {
			uniq = append(uniq, s)
		}
	}
	return uniq
}

// canonicalizeExtra normalizes known set-like fields inside tuple[4] while preserving
// ALL unknown keys untouched for forward compatibility with future registry versions.
func canonicalizeExtra(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	out := make(map[string]any, len(extra))
	for k, v := range extra {
		switch k {
		case "native", "libs", "nativeLibs", "features", "platforms", "skip", "pkgs", "cfg", "insecure":
			out[k] = sortUniqueStringsAny(v)
		case "buildDeps":
			out[k] = canonicalizeDepsList(v)
		case "depsByPlatform":
			if m, ok := v.(map[string]any); ok {
				pm := make(map[string]any, len(m))
				for pk, pv := range m {
					pm[pk] = canonicalizeDepsList(pv)
				}
				out[k] = pm
			} else {
				out[k] = v
			}
		case "nativeByPlatform", "libsByPlatform", "featuresByPlatform":
			if m, ok := v.(map[string]any); ok {
				pm := make(map[string]any, len(m))
				for pk, pv := range m {
					pm[pk] = sortUniqueStringsAny(pv)
				}
				out[k] = pm
			} else {
				out[k] = v
			}
		default:
			// Explicitly preserve unknown keys untouched (nested objects are still key-sorted by json.Marshal)
			out[k] = v
		}
	}
	return out
}

// canonicalizeTuple normalizes a 3..5 element package tuple into its canonical compact form:
//   - strips trailing empty extra ({} / null) and trailing empty deps ([] / null)
//   - converts null deps before a non-empty extra into []
//   - sorts deps and canonicalizes extra while preserving unknown extra keys
func canonicalizeTuple(raw []any) []any {
	if len(raw) < 3 {
		return raw
	}
	t := make([]any, len(raw))
	copy(t, raw)

	if len(t) >= 4 {
		if t[3] == nil {
			t[3] = []any{}
		} else {
			t[3] = canonicalizeDepsList(t[3])
		}
	}
	if len(t) >= 5 {
		if t[4] == nil {
			t = t[:4]
		} else if extraMap, ok := t[4].(map[string]any); ok {
			canon := canonicalizeExtra(extraMap)
			if len(canon) == 0 {
				t = t[:4]
			} else {
				t[4] = canon
			}
		}
	}
	if len(t) == 4 {
		if deps, ok := t[3].([]any); ok && len(deps) == 0 {
			t = t[:3]
		}
	}
	return t
}

// formatShardJSON parses a shard JSON document and returns its canonical compact bytes:
//   - 1 compact line per package: `  "<name>": [<compact-tuple>][,]`
//   - sorted top-level package keys
//   - sorted deps & sorted extra keys (preserving unknown extra keys!)
//   - zero HTML escaping and trailing newline
func formatShardJSON(data []byte) ([]byte, error) {
	if err := checkNoDuplicateJSONKeys(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var entries map[string]any
	if err := dec.Decode(&entries); err != nil {
		return nil, err
	}
	return formatShardEntries(entries)
}

func formatShardEntries(entries map[string]any) ([]byte, error) {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b bytes.Buffer
	b.WriteString("{\n")
	for i, k := range keys {
		keyJSON, err := marshalCompactNoEscape(k)
		if err != nil {
			return nil, err
		}
		val := entries[k]
		if tuple, ok := val.([]any); ok {
			val = canonicalizeTuple(tuple)
		}
		valJSON, err := marshalCompactNoEscape(val)
		if err != nil {
			return nil, err
		}
		b.WriteString("  ")
		b.Write(keyJSON)
		b.WriteString(": ")
		b.Write(valJSON)
		if i < len(keys)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// formatMetaJSON formats meta.json canonically (sorted keys, 2-space indent, trailing newline,
// preserving any unknown forward-compatible keys).
func formatMetaJSON(data []byte) ([]byte, error) {
	if err := checkNoDuplicateJSONKeys(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return marshalIndentNoEscape(doc)
}

// buildCanonicalIndexBytes constructs the exact canonical index.json bytes for absReg.
func buildCanonicalIndexBytes(absReg string) ([]byte, int, error) {
	index := make(map[string][]string, 3)
	total := 0
	for _, eco := range []string{"js", "go", "rust"} {
		namesSet := make(map[string]bool)
		ecoDir := filepath.Join(absReg, "pkg", eco)
		var walkErr error
		_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(ecoDir, path)
			relSlash := filepath.ToSlash(rel)
			if strings.HasPrefix(relSlash, "overrides/") && strings.HasSuffix(relSlash, ".nix") {
				n := strings.TrimSuffix(strings.TrimPrefix(relSlash, "overrides/"), ".nix")
				n = strings.ReplaceAll(n, "__", "/")
				namesSet[n] = true
				return nil
			}
			if strings.HasSuffix(info.Name(), ".json") {
				data, err := os.ReadFile(path)
				if err != nil {
					walkErr = err
					return err
				}
				var m map[string]json.RawMessage
				if err := json.Unmarshal(data, &m); err != nil {
					walkErr = fmt.Errorf("parsing %s: %w", path, err)
					return walkErr
				}
				for k := range m {
					namesSet[k] = true
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, 0, walkErr
		}
		names := make([]string, 0, len(namesSet))
		for n := range namesSet {
			names = append(names, n)
		}
		sort.Strings(names)
		index[eco] = names
		total += len(names)
	}
	data, err := marshalIndentNoEscape(index)
	if err != nil {
		return nil, 0, err
	}
	return data, total, nil
}

// lintKnownExtraTypes validates the value types of KNOWN extra keys in tuple[4]
// while explicitly ignoring any unknown keys (so older CLIs remain forward-compatible
// when new optional fields are introduced in the registry!).
func lintKnownExtraTypes(eco, name string, extra map[string]json.RawMessage) []string {
	var errs []string
	checkString := func(k string, raw json.RawMessage) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s: extra.%s must be a string", eco, name, k))
		}
	}
	checkBool := func(k string, raw json.RawMessage) {
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s: extra.%s must be a boolean", eco, name, k))
		}
	}
	checkStringList := func(k string, raw json.RawMessage) {
		var list []string
		if err := json.Unmarshal(raw, &list); err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s: extra.%s must be an array of strings", eco, name, k))
		}
	}
	checkByPlatform := func(k string, raw json.RawMessage) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s: extra.%s must be an object mapping platform -> array", eco, name, k))
			return
		}
		for plat, v := range m {
			var arr []json.RawMessage
			if err := json.Unmarshal(v, &arr); err != nil {
				errs = append(errs, fmt.Sprintf("%s/%s: extra.%s.%s must be an array", eco, name, k, plat))
			}
		}
	}

	for k, raw := range extra {
		switch k {
		case "desc", "license", "deprecated", "pkg", "entry", "types", "moduleType",
			"imp", "srcSubdir", "crate", "type", "edition", "buildScript":
			checkString(k, raw)
		case "ts", "cgo", "build":
			checkBool(k, raw)
		case "native", "libs", "nativeLibs", "features", "platforms", "skip", "pkgs", "cfg", "insecure":
			checkStringList(k, raw)
		case "buildDeps":
			var arr []json.RawMessage
			if err := json.Unmarshal(raw, &arr); err != nil {
				errs = append(errs, fmt.Sprintf("%s/%s: extra.buildDeps must be an array", eco, name))
			}
		case "depsByPlatform", "nativeByPlatform", "libsByPlatform", "featuresByPlatform":
			checkByPlatform(k, raw)
		default:
			// Unknown keys are intentionally allowed for forward compatibility!
		}
	}
	return errs
}

// cmdRegistryFmt formats every shard JSON file, meta.json, and index.json in a
// nixpm/registry checkout into canonical compact grep-friendly JSON.
func cmdRegistryFmt(args []string) error {
	fs := flag.NewFlagSet("registry fmt", flag.ContinueOnError)
	regDir := fs.String("registry", ".", "Path to local nixpm/registry checkout")
	checkOnly := fs.Bool("check", false, "Exit non-zero if any JSON file is not canonically formatted (do not modify files)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"check": true})); err != nil {
		return err
	}
	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}

	changed, total, err := formatRegistryDir(absReg, *checkOnly)
	if err != nil {
		return err
	}
	if *checkOnly {
		if len(changed) > 0 {
			fmt.Printf("nixpm registry fmt --check FAILED (%d/%d file(s) need formatting):\n", len(changed), total)
			for _, f := range changed {
				fmt.Printf("  - %s\n", f)
			}
			fmt.Printf("Run: nixpm registry fmt --registry %s\n", *regDir)
			return fmt.Errorf("%d registry JSON file(s) not canonically formatted", len(changed))
		}
		fmt.Printf("nixpm registry fmt --check: OK (%d JSON files canonically formatted)\n", total)
		return nil
	}

	if len(changed) == 0 {
		fmt.Printf("nixpm registry fmt: already clean (%d JSON files checked)\n", total)
		return nil
	}
	fmt.Printf("nixpm registry fmt: formatted %d/%d JSON file(s) in %s\n", len(changed), total, absReg)
	return nil
}

func formatRegistryDir(absReg string, checkOnly bool) ([]string, int, error) {
	var changed []string
	total := 0

	// 1. Format meta.json if present
	metaPath := filepath.Join(absReg, "meta.json")
	if orig, err := os.ReadFile(metaPath); err == nil {
		total++
		formatted, err := formatMetaJSON(orig)
		if err != nil {
			return nil, total, fmt.Errorf("formatting meta.json: %w", err)
		}
		if !bytes.Equal(orig, formatted) {
			changed = append(changed, "meta.json")
			if !checkOnly {
				if err := os.WriteFile(metaPath, formatted, 0o644); err != nil {
					return nil, total, err
				}
			}
		}
	}

	// 2. Format every shard JSON under pkg/{js,go,rust}/
	for _, eco := range []string{"js", "go", "rust"} {
		ecoDir := filepath.Join(absReg, "pkg", eco)
		if _, err := os.Stat(ecoDir); err != nil {
			continue
		}
		var walkErr error
		_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
				return nil
			}
			rel, _ := filepath.Rel(absReg, path)
			relSlash := filepath.ToSlash(rel)
			total++
			orig, err := os.ReadFile(path)
			if err != nil {
				walkErr = fmt.Errorf("reading %s: %w", relSlash, err)
				return walkErr
			}
			formatted, err := formatShardJSON(orig)
			if err != nil {
				walkErr = fmt.Errorf("formatting %s: %w", relSlash, err)
				return walkErr
			}
			if !bytes.Equal(orig, formatted) {
				changed = append(changed, relSlash)
				if !checkOnly {
					if err := os.WriteFile(path, formatted, 0o644); err != nil {
						walkErr = err
						return walkErr
					}
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, total, walkErr
		}
	}

	// 3. Format & sync index.json (only for v3+ registries or registries that already have index.json)
	schema := detectRegistrySchema(absReg)
	if schema.HasIndex {
		idxPath := filepath.Join(absReg, "index.json")
		idxFormatted, _, err := buildCanonicalIndexBytes(absReg)
		if err != nil {
			return nil, total, fmt.Errorf("building canonical index.json: %w", err)
		}
		total++
		origIdx, err := os.ReadFile(idxPath)
		if err != nil || !bytes.Equal(origIdx, idxFormatted) {
			changed = append(changed, "index.json")
			if !checkOnly {
				if err := os.WriteFile(idxPath, idxFormatted, 0o644); err != nil {
					return nil, total, err
				}
			}
		}
	}

	sort.Strings(changed)
	return changed, total, nil
}
