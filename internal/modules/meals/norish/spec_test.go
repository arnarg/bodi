package norish

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// TestClientMatchesSpec guards the hand-written client against the vendored
// norish OpenAPI spec: every endpoint it calls must exist, and every JSON
// field it decodes must be a property of the corresponding response.
func TestClientMatchesSpec(t *testing.T) {
	raw, err := os.ReadFile("testdata/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	paths := spec["paths"].(map[string]any)
	schemas := map[string]any{}
	if comps, ok := spec["components"].(map[string]any); ok {
		if s, ok := comps["schemas"].(map[string]any); ok {
			schemas = s
		}
	}
	resolve := func(s map[string]any) map[string]any {
		for {
			ref, ok := s["$ref"].(string)
			if !ok {
				return s
			}
			s = schemas[ref[strings.LastIndex(ref, "/")+1:]].(map[string]any)
		}
	}
	op := func(method, path string) map[string]any {
		p, ok := paths[path].(map[string]any)
		if !ok {
			t.Fatalf("spec has no path %s", path)
		}
		o, ok := p[method].(map[string]any)
		if !ok {
			t.Fatalf("spec has no %s %s", method, path)
		}
		return o
	}
	respSchema := func(o map[string]any) map[string]any {
		r := o["responses"].(map[string]any)["200"].(map[string]any)
		c := r["content"].(map[string]any)["application/json"].(map[string]any)
		return resolve(c["schema"].(map[string]any))
	}
	props := func(s map[string]any) map[string]any {
		s = resolve(s)
		if items, ok := s["items"].(map[string]any); ok {
			s = resolve(items)
		}
		p, _ := s["properties"].(map[string]any)
		return p
	}
	var checkFields func(where string, typ reflect.Type, schema map[string]any)
	checkFields = func(where string, typ reflect.Type, schema map[string]any) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		ps := props(schema)
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			sub, ok := ps[name].(map[string]any)
			if !ok {
				t.Errorf("%s: field %q not in spec", where, name)
				continue
			}
			checkFields(where+"."+name, f.Type, sub)
		}
	}

	search := op("post", "/recipes/search")
	checkFields("SearchResponse", reflect.TypeOf(SearchResponse{}), respSchema(search))
	reqSchema := search["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	checkFields("SearchRequest", reflect.TypeOf(SearchRequest{}), reqSchema)
	checkFields("Recipe", reflect.TypeOf(Recipe{}), respSchema(op("get", "/recipes/{id}")))
	op("get", "/health/live")
}
