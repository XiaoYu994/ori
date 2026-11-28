package console

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func loadOpenAPISpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read api/openapi.yaml: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal api/openapi.yaml: %v", err)
	}
	return doc
}

func asMap(t *testing.T, v any, path string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want map[string]any", path, v)
	}
	return m
}

func asSlice(t *testing.T, v any, path string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s is %T, want []any", path, v)
	}
	return s
}

func validateSchema(t *testing.T, schemas map[string]any, rawSchema map[string]any, val any, path string) {
	t.Helper()
	if err := matchSchema(schemas, rawSchema, val, path); err != nil {
		t.Fatalf("OpenAPI schema mismatch at %s: %v", path, err)
	}
}

func matchSchema(schemas map[string]any, rawSchema map[string]any, val any, path string) error {
	schema := rawSchema
	if ref, ok := rawSchema["$ref"].(string); ok {
		const prefix = "#/components/schemas/"
		if !strings.HasPrefix(ref, prefix) {
			return fmt.Errorf("%s unsupported $ref %q", path, ref)
		}
		target, ok := schemas[strings.TrimPrefix(ref, prefix)].(map[string]any)
		if !ok {
			return fmt.Errorf("%s unknown ref %q", path, ref)
		}
		schema = target
	}

	if oneOf, ok := schema["oneOf"].([]any); ok {
		for _, sub := range oneOf {
			if subMap, ok := sub.(map[string]any); ok {
				if err := matchSchema(schemas, subMap, val, path); err == nil {
					return nil
				}
			}
		}
		return fmt.Errorf("%s value %#v matched none of oneOf", path, val)
	}

	if enumVals, ok := schema["enum"].([]any); ok {
		matched := false
		for _, candidate := range enumVals {
			if fmt.Sprint(candidate) == fmt.Sprint(val) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s value %#v not in enum %v", path, val, enumVals)
		}
	}

	schemaType, _ := schema["type"].(string)
	switch schemaType {
	case "null":
		if val != nil {
			return fmt.Errorf("%s = %#v, want null", path, val)
		}
		return nil
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("%s is %T, want string", path, val)
		}
		return nil
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s is %T, want boolean", path, val)
		}
		return nil
	case "integer":
		f, ok := val.(float64)
		if !ok || math.Trunc(f) != f {
			return fmt.Errorf("%s = %#v (%T), want integer", path, val, val)
		}
		return nil
	case "number":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("%s is %T, want number", path, val)
		}
		return nil
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s is %T, want array", path, val)
		}
		itemSchema, _ := schema["items"].(map[string]any)
		if itemSchema != nil {
			for i, item := range arr {
				if err := matchSchema(schemas, itemSchema, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
		return nil
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s is %T, want object", path, val)
		}
		if reqRaw, ok := schema["required"].([]any); ok {
			for _, rk := range reqRaw {
				key, _ := rk.(string)
				if _, exists := obj[key]; !exists {
					return fmt.Errorf("%s missing required field %q", path, key)
				}
			}
		}
		props, _ := schema["properties"].(map[string]any)
		addProps := schema["additionalProperties"]
		for k, v := range obj {
			if propSchema, exists := props[k].(map[string]any); exists {
				if err := matchSchema(schemas, propSchema, v, path+"."+k); err != nil {
					return err
				}
				continue
			}
			switch ap := addProps.(type) {
			case bool:
				if !ap {
					return fmt.Errorf("%s has unexpected property %q (additionalProperties: false)", path, k)
				}
			case map[string]any:
				if err := matchSchema(schemas, ap, v, path+"."+k); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return nil
}
