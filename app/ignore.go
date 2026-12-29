package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// fieldPath is a JSON Pointer (RFC 6901) split into its keys, with "*" for
// every item of a list or every key of a map.
type fieldPath []string

// ignoreRule names a field of some types whose changes alone aren't worth a
// commit.
type ignoreRule struct {
	types excludeRule
	field fieldPath
}

// parseIgnoreChanges reads PICKLE_IGNORE_CHANGES, a list of Kind:/json/pointer,
// Kind.group:/json/pointer or *.group:/json/pointer entries:
//
//	ConfigMap:/metadata/annotations/example.com~1heartbeat
//	Widget.example.com:/spec/lastSeen
//
// The field stays in the file, with the value it had when something else last
// changed.
func parseIgnoreChanges(v string) ([]ignoreRule, error) {
	const envVar = "PICKLE_IGNORE_CHANGES"
	var out []ignoreRule
	for _, f := range splitList(v) {
		kind, pointer, ok := strings.Cut(f, ":")
		if !ok || !strings.HasPrefix(pointer, "/") || pointer == "/" {
			return nil, fmt.Errorf("%s: invalid entry %q (use Kind:/path/to/field)", envVar, f)
		}
		types, err := parseKindRules(envVar, kind)
		if err != nil {
			return nil, err
		}
		if len(types) != 1 {
			return nil, fmt.Errorf("%s: invalid entry %q (use Kind:/path/to/field)", envVar, f)
		}
		keys := strings.Split(pointer[1:], "/")
		for i, k := range keys {
			keys[i] = strings.ReplaceAll(strings.ReplaceAll(k, "~1", "/"), "~0", "~")
		}
		if len(keys) == 1 || keys[0] == "metadata" && keys[1] != "annotations" && keys[1] != "labels" {
			return nil, fmt.Errorf("%s: %q covers too much; name a field below it", envVar, f)
		}
		out = append(out, ignoreRule{types: types[0], field: keys})
	}
	return out, nil
}

func (c *config) ignoredFields(group, resource, kind string) []fieldPath {
	var out []fieldPath
	for _, r := range c.IgnoreChanges {
		if r.types.matches(group, resource, kind) {
			out = append(out, r.field)
		}
	}
	return out
}

// withoutFields is a file's object as JSON, less the given fields.
func withoutFields(content []byte, fields []fieldPath) ([]byte, bool) {
	var o map[string]any
	if yaml.Unmarshal(content, &o) != nil {
		return nil, false
	}
	for _, f := range fields {
		removeField(o, f)
	}
	b, err := json.Marshal(o)
	return b, err == nil
}

func removeField(v any, f fieldPath) {
	last := len(f) == 1
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if f[0] != "*" && f[0] != k {
				continue
			}
			if last {
				delete(t, k)
			} else {
				removeField(x, f[1:])
				if m, ok := x.(map[string]any); ok && len(m) == 0 {
					delete(t, k) // an annotation that comes and goes leaves no empty map behind
				}
			}
		}
	case []any:
		for i, x := range t {
			if f[0] != "*" && f[0] != strconv.Itoa(i) {
				continue
			}
			if last {
				t[i] = nil
			} else {
				removeField(x, f[1:])
			}
		}
	}
}
