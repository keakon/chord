package workflow

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// parsePointer accepts the RFC 6901 subset used by workflow input mappings:
// an empty pointer selects the whole value, otherwise every segment starts
// with '/'. Escapes ~1 (/) and ~0 (~) are decoded. No expressions are allowed.
func parsePointer(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("JSON Pointer %q must be empty or start with '/'", path)
	}
	raw := strings.Split(path[1:], "/")
	segments := make([]string, len(raw))
	for i, seg := range raw {
		var b strings.Builder
		for j := 0; j < len(seg); j++ {
			if seg[j] != '~' {
				b.WriteByte(seg[j])
				continue
			}
			if j+1 >= len(seg) {
				return nil, fmt.Errorf("JSON Pointer %q has an incomplete escape", path)
			}
			switch seg[j+1] {
			case '0':
				b.WriteByte('~')
			case '1':
				b.WriteByte('/')
			default:
				return nil, fmt.Errorf("JSON Pointer %q has invalid escape ~%c", path, seg[j+1])
			}
			j++
		}
		segments[i] = b.String()
	}
	if len(segments) > MaxInputPathSegments {
		return nil, fmt.Errorf("JSON Pointer has more than %d segments", MaxInputPathSegments)
	}
	return segments, nil
}

// resolvePointer walks a decoded JSON value. Arrays accept decimal indices;
// objects accept exact key matches. A missing location is reported with the
// full path so a failed mapping can be traced back to its node.
func resolvePointer(root any, path string) (any, error) {
	segments, err := parsePointer(path)
	if err != nil {
		return nil, err
	}
	return resolveSegments(root, segments, path)
}

func resolveSegments(value any, segments []string, path string) (any, error) {
	current := value
	for i, seg := range segments {
		switch typed := current.(type) {
		case map[string]any:
			next, ok := typed[seg]
			if !ok {
				return nil, fmt.Errorf("JSON Pointer %q: object has no key %q", path, seg)
			}
			current = next
		case []any:
			idx, err := parseArrayIndex(seg)
			if err != nil || idx >= len(typed) {
				return nil, fmt.Errorf("JSON Pointer %q: invalid array index %q", path, seg)
			}
			current = typed[idx]
		default:
			return nil, fmt.Errorf("JSON Pointer %q: cannot descend into %T at segment %d", path, current, i)
		}
	}
	return current, nil
}

func parseArrayIndex(segment string) (int, error) {
	if segment == "" || (len(segment) > 1 && segment[0] == '0') {
		return 0, fmt.Errorf("invalid array index %q", segment)
	}
	for _, r := range segment {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid array index %q", segment)
		}
	}
	return strconv.Atoi(segment)
}

// decodeJSONValue decodes one canonical JSON document with numbers preserved
// as json.Number so mapped values serialize without float rounding.
func decodeJSONValue(raw json.RawMessage, what string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, fmt.Errorf("%s must be valid JSON: %w", what, err)
	}
	return value, nil
}

func schemaAt(schema map[string]any, segments []string, path string) (map[string]any, error) {
	node := schema
	for i, seg := range segments {
		if len(node) == 0 {
			return nil, fmt.Errorf("JSON Pointer %q has no schema at segment %d", path, i)
		}
		typ, _ := node["type"].(string)
		switch typ {
		case "array":
			_, err := parseArrayIndex(seg)
			if err != nil {
				return nil, fmt.Errorf("JSON Pointer %q: invalid array index %q", path, seg)
			}
			items, ok := node["items"].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("JSON Pointer %q: schema has no items at segment %d", path, i)
			}
			node = items
		case "", "object":
			props, ok := node["properties"].(map[string]any)
			if child, found := props[seg].(map[string]any); found {
				node = child
				continue
			}
			if typ == "" {
				if _, hasItems := node["items"]; hasItems {
					if _, err := parseArrayIndex(seg); err == nil {
						items, ok := node["items"].(map[string]any)
						if !ok {
							return nil, fmt.Errorf("JSON Pointer %q: schema has invalid items at segment %d", path, i)
						}
						node = items
						continue
					}
				}
			}
			if !ok {
				return nil, fmt.Errorf("JSON Pointer %q: schema has no properties at segment %d", path, i)
			}
			return nil, fmt.Errorf("JSON Pointer %q: schema has no property %q", path, seg)
		default:
			return nil, fmt.Errorf("JSON Pointer %q descends into non-object type %q at segment %d", path, typ, i)
		}
	}
	return node, nil
}
