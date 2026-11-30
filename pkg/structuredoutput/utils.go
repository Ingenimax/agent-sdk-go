package structuredoutput

import (
	"reflect"
	"strings"

	"github.com/Ingenimax/agent-sdk-go/pkg/interfaces"
)

// NewResponseFormat creates a ResponseFormat from a struct type
func NewResponseFormat(v interface{}) *interfaces.ResponseFormat {
	t := reflect.TypeOf(v)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	schema := interfaces.JSONSchema{
		"type":       "object",
		"properties": getJSONSchema(t),
		"required":   getRequiredFields(t),
	}

	return &interfaces.ResponseFormat{
		Type:   interfaces.ResponseFormatJSON,
		Name:   t.Name(),
		Schema: schema,
	}
}

// jsonField is a struct field that encoding/json encodes, with the name it is
// encoded under.
type jsonField struct {
	reflect.StructField
	name     string
	promoted bool
}

// jsonFields lists the fields of t the way encoding/json sees them: unexported
// fields and fields tagged json:"-" are left out, and the fields of an embedded
// struct without a JSON name are promoted into t. A field declared on t wins
// over a promoted field with the same name.
func jsonFields(t reflect.Type) []jsonField {
	var all []jsonField
	declared := make(map[string]bool)
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if field.Anonymous {
			embedded := field.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				if name == "" {
					for _, f := range jsonFields(embedded) {
						f.promoted = true
						all = append(all, f)
					}
					continue
				}
			} else if !field.IsExported() {
				continue
			}
		} else if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		declared[name] = true
		all = append(all, jsonField{StructField: field, name: name})
	}

	fields := all[:0]
	seen := make(map[string]bool)
	for _, f := range all {
		if seen[f.name] || (f.promoted && declared[f.name]) {
			continue
		}
		seen[f.name] = true
		fields = append(fields, f)
	}
	return fields
}

func getJSONSchema(t reflect.Type) map[string]any {
	properties := make(map[string]any)
	for _, field := range jsonFields(t) {
		jsonTag := field.name

		fieldType := field.Type
		// Handle pointer types by getting the underlying element type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		// Handle nested structs (including pointer to structs)
		if fieldType.Kind() == reflect.Struct {
			requiredFields := getRequiredFields(fieldType)
			// Ensure required is an empty array instead of null when no required fields
			if requiredFields == nil {
				requiredFields = []string{}
			}

			properties[jsonTag] = map[string]any{
				"type":        "object",
				"description": field.Tag.Get("description"),
				"properties":  getJSONSchema(fieldType),
				"required":    requiredFields,
			}
		} else if fieldType.Kind() == reflect.Slice || fieldType.Kind() == reflect.Array {
			// Handle arrays/slices with items property
			itemType := fieldType.Elem()
			// Handle pointer element types in slices
			if itemType.Kind() == reflect.Pointer {
				itemType = itemType.Elem()
			}

			// If the slice contains structs, we need to handle them specially
			if itemType.Kind() == reflect.Struct {
				properties[jsonTag] = map[string]any{
					"type":        "array",
					"description": field.Tag.Get("description"),
					"items": map[string]any{
						"type":       "object",
						"properties": getJSONSchema(itemType),
						"required":   getRequiredFields(itemType),
					},
				}
			} else {
				properties[jsonTag] = map[string]any{
					"type":        "array",
					"description": field.Tag.Get("description"),
					"items": map[string]string{
						"type": getJSONType(itemType),
					},
				}
			}
		} else if fieldType.Kind() == reflect.Map {
			// For maps, we can specify that it's an object with additional properties
			valueType := fieldType.Elem()
			properties[jsonTag] = map[string]any{
				"type":        "object",
				"description": field.Tag.Get("description"),
				"additionalProperties": map[string]string{
					"type": getJSONType(valueType),
				},
			}
		} else {
			properties[jsonTag] = map[string]interface{}{
				"type":        getJSONType(fieldType),
				"description": field.Tag.Get("description"),
			}
		}
	}
	return properties
}

func getJSONType(t reflect.Type) string {
	// Handle pointer types
	if t.Kind() == reflect.Pointer {
		return getJSONType(t.Elem())
	}

	switch t.Kind() {
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "integer"
	case reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Bool:
		return "boolean"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map:
		return "object"
	case reflect.Struct:
		return "object"
	case reflect.Interface:
		return "object"
	default:
		return "string"
	}
}

func getRequiredFields(t reflect.Type) []string {
	var required []string
	for _, field := range jsonFields(t) {
		if !strings.Contains(field.Tag.Get("json"), "omitempty") {
			required = append(required, field.name)
		}
	}
	// Ensure we return an empty array instead of nil
	if required == nil {
		return []string{}
	}
	return required
}
