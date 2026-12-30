package plugin

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// The schema of a body is derived from the Go type that builds it, so the two cannot differ. A member is required
// unless its tag says omitempty or omitzero: a member that is absent was not read, which is never written as null or
// zero.

var bodyTypes = map[string]reflect.Type{
	typeCluster:    reflect.TypeFor[clusterBody](),
	typeHost:       reflect.TypeFor[hostBody](),
	typeOSD:        reflect.TypeFor[osdBody](),
	typePool:       reflect.TypeFor[poolBody](),
	typeBucket:     reflect.TypeFor[bucketBody](),
	typeRule:       reflect.TypeFor[ruleBody](),
	typePG:         reflect.TypeFor[pgBody](),
	typeMonitor:    reflect.TypeFor[monBody](),
	typeManager:    reflect.TypeFor[mgrBody](),
	typeMDS:        reflect.TypeFor[mdsBody](),
	typeFilesystem: reflect.TypeFor[fsBody](),
}

var timeType = reflect.TypeFor[time.Time]()

// schemaOf describes a Go type as JSON Schema 2020-12.
func schemaOf(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	case t == reflect.TypeFor[json.RawMessage]():
		return map[string]any{}
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer", "minimum": 0}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		return map[string]any{"type": "array", "items": schemaOf(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": schemaOf(t.Elem())}
	case reflect.Struct:
		properties := map[string]any{}
		var required []string
		collect(t, properties, &required)
		schema := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	return map[string]any{}
}

// collect adds the members of a struct, with those of its embedded structs as encoding/json flattens them.
func collect(t reflect.Type, properties map[string]any, required *[]string) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Struct {
				collect(ft, properties, required)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		properties[name] = schemaOf(f.Type)
		if !strings.Contains(options, "omitempty") && !strings.Contains(options, "omitzero") {
			*required = append(*required, name)
		}
	}
}

// schemaDocument is the document of one type's body.
func schemaDocument(typ string) (json.RawMessage, bool) {
	t, ok := bodyTypes[typ]
	if !ok {
		return nil, false
	}
	schema := schemaOf(t)
	if lacking := recordMayLack[typ]; len(lacking) > 0 {
		var required []string
		for _, name := range schema["required"].([]string) {
			if !slices.Contains(lacking, name) {
				required = append(required, name)
			}
		}
		schema["required"] = required
	}
	schema["$schema"] = resource.DialectJSONSchema202012
	schema["title"] = typ
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	return raw, true
}
