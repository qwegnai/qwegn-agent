package tools_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/tools"
)

func TestValidateOutputAgainstSchema(t *testing.T) {
	t.Parallel()

	schema := json.RawMessage(`{
		"type":"object",
		"required":["status","findings"],
		"additionalProperties":false,
		"properties":{
			"status":{"type":"string","enum":["ok","fail"]},
			"count":{"type":"integer"},
			"findings":{
				"type":"array",
				"minItems":1,
				"items":{
					"type":"object",
					"required":["path","line"],
					"properties":{
						"path":{"type":"string","minLength":1},
						"line":{"type":"integer"}
					}
				}
			}
		}
	}`)

	if err := tools.ValidateSchemaDefinition(schema); err != nil {
		t.Fatalf("ValidateSchemaDefinition: %v", err)
	}

	// Valid direct JSON.
	norm, err := tools.ValidateOutputAgainstSchema(schema, `{"status":"ok","findings":[{"path":"a.go","line":12}],"count":1}`)
	if err != nil {
		t.Fatalf("expected valid direct JSON, got err=%v", err)
	}
	if !strings.Contains(norm, `"status":"ok"`) {
		t.Fatalf("unexpected compact JSON: %s", norm)
	}

	// Valid JSON wrapped in single markdown fence.
	fenced := "Here is the report:\n```json\n{\n  \"status\": \"fail\",\n  \"findings\": [{\"path\": \"b.go\", \"line\": 5}]\n}\n```"
	if _, err := tools.ValidateOutputAgainstSchema(schema, fenced); err != nil {
		t.Fatalf("expected valid fenced JSON, got err=%v", err)
	}

	// Missing required key.
	if _, err := tools.ValidateOutputAgainstSchema(schema, `{"status":"ok"}`); err == nil || !strings.Contains(err.Error(), "findings") {
		t.Fatalf("expected missing required findings error, got %v", err)
	}

	// Bad enum + non-integer + extra property.
	if _, err := tools.ValidateOutputAgainstSchema(schema, `{"status":"maybe","findings":[{"path":"a.go","line":1}]}`); err == nil || !strings.Contains(err.Error(), "enum") {
		t.Fatalf("expected enum error, got %v", err)
	}
	if _, err := tools.ValidateOutputAgainstSchema(schema, `{"status":"ok","extra":true,"findings":[{"path":"a.go","line":1}]}`); err == nil || !strings.Contains(err.Error(), "additional property") {
		t.Fatalf("expected additionalProperties error, got %v", err)
	}
	if _, err := tools.ValidateOutputAgainstSchema(schema, `{"status":"ok","findings":[{"path":"a.go","line":1.5}]}`); err == nil || !strings.Contains(err.Error(), "integer") {
		t.Fatalf("expected integer error, got %v", err)
	}
}
