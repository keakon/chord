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
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(typed) {
				return nil, fmt.Errorf("JSON Pointer %q: invalid array index %q", path, seg)
			}
			current = typed[idx]
		default:
			return nil, fmt.Errorf("JSON Pointer %q: cannot descend into %T at segment %d", path, current, i)
		}
	}
	return current, nil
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

// pointerInSchema checks that a pointer names a location declared by a schema.
// It is intentionally conservative: an undeclared field fails validation
// instead of relying on the worker to guess what the caller meant.
func pointerInSchema(schema map[string]any, path string) error {
	segments, err := parsePointer(path)
	if err != nil {
		return err
	}
	node := schema
	for i, seg := range segments {
		if len(node) == 0 {
			return fmt.Errorf("JSON Pointer %q has no schema at segment %d", path, i)
		}
		if typ, _ := node["type"].(string); typ != "" && typ != "object" {
			return fmt.Errorf("JSON Pointer %q descends into non-object type %q at segment %d", path, typ, i)
		}
		props, ok := node["properties"].(map[string]any)
		if !ok {
			return fmt.Errorf("JSON Pointer %q: schema has no properties at segment %d", path, i)
		}
		child, ok := props[seg].(map[string]any)
		if !ok {
			return fmt.Errorf("JSON Pointer %q: schema has no property %q", path, seg)
		}
		node = child
	}
	return nil
}
