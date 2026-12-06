package coding

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// schemaErrors reports where value, as decoded from JSON, departs from a
// JSON Schema: each problem is a path ("answer.findings[0].severity") and
// what is wrong there. It knows the keywords structured answers use:
// type (one or a list), enum, const, properties, required,
// additionalProperties, items, minItems, maxItems, minLength, maxLength,
// minimum, maximum, anyOf and oneOf. Other keywords, such as format and
// pattern, are not checked.
func schemaErrors(path string, schema map[string]any, value any) []string {
	if t, ok := schema["type"]; ok {
		kinds := stringList(t)
		if len(kinds) > 0 && !slices.ContainsFunc(kinds, func(k string) bool { return hasType(k, value) }) {
			return []string{fmt.Sprintf("%s: %s is not %s", path, jsonKind(value), strings.Join(kinds, " or "))}
		}
	}
	var errs []string
	if enum, ok := schema["enum"]; ok {
		if !slices.ContainsFunc(anyList(enum), func(e any) bool { return jsonEqual(e, value) }) {
			errs = append(errs, fmt.Sprintf("%s: %s is not one of %s", path, show(value), show(enum)))
		}
	}
	if c, ok := schema["const"]; ok && !jsonEqual(c, value) {
		errs = append(errs, fmt.Sprintf("%s: %s is not %s", path, show(value), show(c)))
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		subs, ok := schema[key]
		if !ok {
			continue
		}
		matched := 0
		for _, sub := range anyList(subs) {
			if m, ok := sub.(map[string]any); ok && len(schemaErrors(path, m, value)) == 0 {
				matched++
			}
		}
		if matched == 0 || key == "oneOf" && matched > 1 {
			errs = append(errs, fmt.Sprintf("%s: %s matches %d of the %s alternatives", path, show(value), matched, key))
		}
	}
	switch v := value.(type) {
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		for _, name := range stringList(schema["required"]) {
			if _, ok := v[name]; !ok {
				errs = append(errs, fmt.Sprintf("%s.%s: required but missing", path, name))
			}
		}
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if sub, ok := props[name].(map[string]any); ok {
				errs = append(errs, schemaErrors(path+"."+name, sub, v[name])...)
				continue
			}
			switch extra := schema["additionalProperties"].(type) {
			case bool:
				if !extra {
					errs = append(errs, fmt.Sprintf("%s.%s: not in the schema", path, name))
				}
			case map[string]any:
				errs = append(errs, schemaErrors(path+"."+name, extra, v[name])...)
			}
		}
	case []any:
		if n, ok := number(schema["minItems"]); ok && float64(len(v)) < n {
			errs = append(errs, fmt.Sprintf("%s: %d items, fewer than %v", path, len(v), n))
		}
		if n, ok := number(schema["maxItems"]); ok && float64(len(v)) > n {
			errs = append(errs, fmt.Sprintf("%s: %d items, more than %v", path, len(v), n))
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range v {
				errs = append(errs, schemaErrors(fmt.Sprintf("%s[%d]", path, i), items, item)...)
			}
		}
	case string:
		n := utf8.RuneCountInString(v)
		if m, ok := number(schema["minLength"]); ok && float64(n) < m {
			errs = append(errs, fmt.Sprintf("%s: %d characters, fewer than %v", path, n, m))
		}
		if m, ok := number(schema["maxLength"]); ok && float64(n) > m {
			errs = append(errs, fmt.Sprintf("%s: %d characters, more than %v", path, n, m))
		}
	default:
		if f, isNum := number(value); isNum {
			if m, ok := number(schema["minimum"]); ok && f < m {
				errs = append(errs, fmt.Sprintf("%s: %v is less than %v", path, f, m))
			}
			if m, ok := number(schema["maximum"]); ok && f > m {
				errs = append(errs, fmt.Sprintf("%s: %v is more than %v", path, f, m))
			}
		}
	}
	return errs
}

func hasType(kind string, v any) bool {
	switch kind {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := number(v)
		return ok
	case "integer":
		f, ok := number(v)
		return ok && f == math.Trunc(f)
	}
	return true
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	}
	if _, ok := number(v); ok {
		return "a number"
	}
	return fmt.Sprintf("%T", v)
}

// number reads a JSON number, however it was decoded or written.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// stringList reads a keyword that is a string or a list of strings, as
// written in Go ([]string) or decoded from JSON ([]any).
func stringList(v any) []string {
	switch l := v.(type) {
	case string:
		return []string{l}
	case []string:
		return l
	case []any:
		out := make([]string, 0, len(l))
		for _, e := range l {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// anyList reads a keyword that is a list, whatever its Go element type.
func anyList(v any) []any {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return nil
	}
	out := make([]any, rv.Len())
	for i := range out {
		out[i] = rv.Index(i).Interface()
	}
	return out
}

// jsonEqual compares two values as JSON, so 1 and 1.0 are equal.
func jsonEqual(a, b any) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	var na, nb any
	_ = json.Unmarshal(ra, &na)
	_ = json.Unmarshal(rb, &nb)
	return reflect.DeepEqual(na, nb)
}

func show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
