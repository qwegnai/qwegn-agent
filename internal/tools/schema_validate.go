package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxOutputSchemaBytes = 8192

// ValidateSchemaDefinition checks that rawSchema is a well-formed JSON Schema object within size bounds.
func ValidateSchemaDefinition(rawSchema json.RawMessage) error {
	trimmed := bytes.TrimSpace(rawSchema)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) > maxOutputSchemaBytes {
		return fmt.Errorf("%w: output_schema exceeds %d bytes", ErrInvalidArgs, maxOutputSchemaBytes)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return fmt.Errorf("%w: output_schema must be a JSON object", ErrInvalidArgs)
	}
	if t, ok := obj["type"]; ok {
		ts, okStr := t.(string)
		if !okStr || !isSupportedSchemaType(ts) {
			return fmt.Errorf("%w: output_schema unsupported type %v", ErrInvalidArgs, t)
		}
	}
	return nil
}

// ValidateOutputAgainstSchema parses raw JSON (directly or from one fenced block) and validates it against rawSchema.
// On success it returns compact canonical JSON.
func ValidateOutputAgainstSchema(rawSchema json.RawMessage, text string) (string, error) {
	if len(bytes.TrimSpace(rawSchema)) == 0 {
		return strings.TrimSpace(text), nil
	}
	var schema map[string]any
	if err := json.Unmarshal(rawSchema, &schema); err != nil || schema == nil {
		return "", errors.New("invalid output_schema definition")
	}

	candidate, ok := extractJSONCandidate(text)
	if !ok {
		return "", errors.New("output does not contain valid JSON")
	}
	dec := json.NewDecoder(strings.NewReader(candidate))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return "", fmt.Errorf("invalid JSON: %w", err)
	}

	if err := validateSchemaNode("$", schema, val); err != nil {
		return "", err
	}
	compact, err := json.Marshal(val)
	if err != nil {
		return "", err
	}
	return string(compact), nil
}

func extractJSONCandidate(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, true
	}
	var candidate string
	rest := trimmed
	for {
		_, after, found := strings.Cut(rest, "```")
		if !found {
			break
		}
		header, bodyStart, hasNL := strings.Cut(after, "\n")
		if !hasNL {
			break
		}
		lang := strings.ToLower(strings.TrimSpace(header))
		rawBlock, remainder, hasEnd := strings.Cut(bodyStart, "```")
		if !hasEnd {
			break
		}
		block := strings.TrimSpace(rawBlock)
		if (lang == "" || lang == "json") && json.Valid([]byte(block)) {
			if candidate != "" {
				return "", false
			}
			candidate = block
		}
		rest = remainder
	}
	return candidate, candidate != ""
}

func validateSchemaNode(path string, schema map[string]any, val any) error {
	if enumRaw, hasEnum := schema["enum"]; hasEnum {
		if err := validateEnumValue(path, enumRaw, val); err != nil {
			return err
		}
	}
	if typeRaw, hasType := schema["type"]; hasType {
		expected, _ := typeRaw.(string)
		if err := validateTypeValue(path, expected, val); err != nil {
			return err
		}
	}
	switch typed := val.(type) {
	case map[string]any:
		return validateObjectNode(path, schema, typed)
	case []any:
		return validateArrayNode(path, schema, typed)
	case string:
		return validateStringNode(path, schema, typed)
	}
	return nil
}

func validateObjectNode(path string, schema, obj map[string]any) error {
	if reqRaw, ok := schema["required"].([]any); ok {
		for _, item := range reqRaw {
			key, okStr := item.(string)
			if !okStr {
				continue
			}
			if _, exists := obj[key]; !exists {
				return fmt.Errorf("%s: missing required property %q", path, key)
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	allowExtra := true
	if ap, ok := schema["additionalProperties"].(bool); ok {
		allowExtra = ap
	}
	for key, propVal := range obj {
		subSchema, known := props[key].(map[string]any)
		if !known {
			if !allowExtra {
				return fmt.Errorf("%s.%s: additional property is not allowed", path, key)
			}
			continue
		}
		if err := validateSchemaNode(path+"."+key, subSchema, propVal); err != nil {
			return err
		}
	}
	return nil
}

func validateArrayNode(path string, schema map[string]any, arr []any) error {
	if minIt, ok := asIntBound(schema["minItems"]); ok && len(arr) < minIt {
		return fmt.Errorf("%s: array length %d < minItems %d", path, len(arr), minIt)
	}
	if maxIt, ok := asIntBound(schema["maxItems"]); ok && len(arr) > maxIt {
		return fmt.Errorf("%s: array length %d > maxItems %d", path, len(arr), maxIt)
	}
	itemSchema, hasItems := schema["items"].(map[string]any)
	if !hasItems {
		return nil
	}
	for i, elem := range arr {
		elemPath := fmt.Sprintf("%s[%d]", path, i)
		if err := validateSchemaNode(elemPath, itemSchema, elem); err != nil {
			return err
		}
	}
	return nil
}

func validateStringNode(path string, schema map[string]any, s string) error {
	n := utf8.RuneCountInString(s)
	if minLen, ok := asIntBound(schema["minLength"]); ok && n < minLen {
		return fmt.Errorf("%s: string length %d < minLength %d", path, n, minLen)
	}
	if maxLen, ok := asIntBound(schema["maxLength"]); ok && n > maxLen {
		return fmt.Errorf("%s: string length %d > maxLength %d", path, n, maxLen)
	}
	return nil
}

func validateTypeValue(path, expected string, val any) error {
	if expected == "" {
		return nil
	}
	if matchesSchemaType(expected, val) {
		return nil
	}
	return fmt.Errorf("%s: expected type %s", path, expected)
}

func matchesSchemaType(expected string, val any) bool {
	switch expected {
	case "null":
		return val == nil
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "number":
		return isJSONNumber(val)
	case "integer":
		return isJSONInteger(val)
	default:
		return false
	}
}

func validateEnumValue(path string, enumRaw, val any) error {
	items, ok := enumRaw.([]any)
	if !ok {
		return nil
	}
	valNorm := canonicalJSONValue(val)
	for _, candidate := range items {
		if canonicalJSONValue(candidate) == valNorm {
			return nil
		}
	}
	return fmt.Errorf("%s: value %s is not in enum %v", path, valNorm, items)
}

func canonicalJSONValue(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

func isJSONNumber(v any) bool {
	switch n := v.(type) {
	case json.Number:
		_, err := n.Float64()
		return err == nil
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	case int, int64:
		return true
	default:
		return false
	}
}

func isJSONInteger(v any) bool {
	switch n := v.(type) {
	case json.Number:
		if _, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
			return true
		}
		f, err := n.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	case int, int64:
		return true
	default:
		return false
	}
}

func asIntBound(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	case float64:
		return int(n), true
	case int:
		return n, true
	default:
		return 0, false
	}
}

func isSupportedSchemaType(t string) bool {
	switch t {
	case "object", "array", "string", "number", "integer", "boolean", "null":
		return true
	default:
		return false
	}
}
