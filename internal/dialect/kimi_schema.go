package dialect

import (
	"bytes"
	"encoding/json"
	"math/big"
)

func KimiToolSchema(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`"enum"`)) && !bytes.Contains(raw, []byte(`"const"`)) {
		return raw
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return raw
	}
	if !patchKimiSchema(schema, 0) {
		return raw
	}
	result, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return result
}

func patchKimiSchema(schema map[string]json.RawMessage, depth int) bool {
	if depth >= 64 {
		return false
	}
	changed := false
	if _, explicit := schema["type"]; !explicit {
		var values []json.RawMessage
		if value, exists := schema["const"]; exists {
			values = []json.RawMessage{value}
		} else {
			_ = json.Unmarshal(schema["enum"], &values)
		}
		if kind := kimiValueType(values); kind != nil {
			schema["type"] = kind
			changed = true
		}
	}
	patchChild := func(raw json.RawMessage) json.RawMessage {
		var child map[string]json.RawMessage
		if json.Unmarshal(raw, &child) != nil || child == nil || !patchKimiSchema(child, depth+1) {
			return nil
		}
		result, _ := json.Marshal(child)
		return result
	}
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		var children map[string]json.RawMessage
		if json.Unmarshal(schema[key], &children) != nil {
			continue
		}
		modified := false
		for name, child := range children {
			if result := patchChild(child); result != nil {
				children[name] = result
				modified = true
			}
		}
		if modified {
			schema[key], _ = json.Marshal(children)
			changed = true
		}
	}
	for _, key := range []string{"items", "additionalItems", "additionalProperties", "unevaluatedItems", "unevaluatedProperties", "propertyNames", "contains", "not", "if", "then", "else"} {
		if result := patchChild(schema[key]); result != nil {
			schema[key], changed = result, true
		}
	}
	for _, key := range []string{"items", "prefixItems", "allOf", "anyOf", "oneOf"} {
		var children []json.RawMessage
		if json.Unmarshal(schema[key], &children) != nil {
			continue
		}
		modified := false
		for index, child := range children {
			if result := patchChild(child); result != nil {
				children[index], modified = result, true
			}
		}
		if modified {
			schema[key], _ = json.Marshal(children)
			changed = true
		}
	}
	return changed
}

func kimiValueType(values []json.RawMessage) json.RawMessage {
	var kind string
	var nullable bool
	for _, value := range values {
		value = bytes.TrimSpace(value)
		if len(value) == 0 {
			return nil
		}
		var next string
		switch value[0] {
		case 'n':
			nullable = true
			continue
		case '"':
			next = "string"
		case 't', 'f':
			next = "boolean"
		case '[', '{':
			return nil
		default:
			next = "number"
			if len(value) < 128 && bytes.IndexAny(value, "eE") < 0 {
				if number, ok := new(big.Rat).SetString(string(value)); ok && number.IsInt() {
					next = "integer"
				}
			}
		}
		switch {
		case kind == "" || kind == next:
			kind = next
		case kind == "number" && next == "integer", kind == "integer" && next == "number":
			kind = "number"
		default:
			return nil
		}
	}
	if kind == "" {
		return nil
	}
	if nullable {
		result, _ := json.Marshal([]string{kind, "null"})
		return result
	}
	result, _ := json.Marshal(kind)
	return result
}
