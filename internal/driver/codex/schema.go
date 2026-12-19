package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// The strict output format needs closed objects with all fields present.
// Keep conditional constraints in the original schema for local validation.
func strictSchema(raw json.RawMessage) (json.RawMessage, error) {
	var schema map[string]any
	if json.Unmarshal(raw, &schema) != nil || schema["type"] != "object" || !projectSchema(schema) {
		return nil, errors.New("codex: unsupported output schema")
	}

	return json.Marshal(schema)
}

func projectSchema(schema map[string]any) bool {
	delete(schema, "if")
	delete(schema, "then")

	switch schema["type"] {
	case "object":
		props, _ := schema["properties"].(map[string]any)
		if props == nil {
			return false
		}

		schema["additionalProperties"] = false

		schema["required"] = slices.Sorted(maps.Keys(props))
		for _, v := range props {
			child, _ := v.(map[string]any)
			if !projectSchema(child) {
				return false
			}
		}
	case "array":
		items, _ := schema["items"].(map[string]any)

		return projectSchema(items)
	case "string", "integer", "boolean", "number":
	default:
		return false
	}

	return true
}

func validOutput(original, projected, answer json.RawMessage) bool {
	// Reject ambiguous duplicate keys before the runner decodes typed fields.
	dec := json.NewDecoder(bytes.NewReader(answer))
	nodes := 100000

	v, ok := readValue(dec, 0, &nodes)
	if _, err := dec.Token(); !ok || err != io.EOF {
		return false
	}

	for _, schema := range []json.RawMessage{projected, original} {
		var contract jsonschema.Schema
		if json.Unmarshal(schema, &contract) != nil {
			return false
		}

		resolved, err := contract.Resolve(nil)
		if err != nil || resolved.Validate(v) != nil {
			return false
		}
	}

	return true
}
