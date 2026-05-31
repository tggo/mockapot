package oas

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSpec(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustLoad(t *testing.T, name, body string) *Spec {
	t.Helper()
	s, err := Load(writeSpec(t, name, body))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLoadErrors(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: want an error")
	}
	if _, err := Load(writeSpec(t, "bad.yaml", "openapi: [unclosed")); err == nil {
		t.Error("broken openapi 3 yaml: want an error")
	}
	_, err := Load(writeSpec(t, "bad2.yaml", "swagger: \"2.0\"\npaths: [unclosed"))
	if err == nil || !strings.Contains(err.Error(), "bad2.yaml") {
		t.Errorf("broken swagger 2 yaml: err = %v, want one naming the file", err)
	}
	// valid YAML, but "paths" has the wrong type for a Swagger 2 document
	_, err = Load(writeSpec(t, "bad3.yaml", "swagger: \"2.0\"\npaths: 5\n"))
	if err == nil || !strings.Contains(err.Error(), "swagger 2") {
		t.Errorf("swagger 2 with wrong types: err = %v", err)
	}
}

const swagger2 = `swagger: "2.0"
info: {title: pets, version: "1"}
basePath: /v2
paths:
  /pets/{id}:
    get:
      parameters:
        - {name: id, in: path, required: true, type: string}
      responses:
        "200":
          description: ok
          schema:
            type: object
            properties:
              name: {type: string}
`

func TestSwagger2IsConvertedAndMatchedUnderBasePath(t *testing.T) {
	// the same spec as JSON exercises the json.Valid branch of isSwagger2
	js := `{"swagger":"2.0","info":{"title":"p","version":"1"},"basePath":"/v2","paths":{"/pets/{id}":{"get":{"parameters":[{"name":"id","in":"path","required":true,"type":"string"}],"responses":{"200":{"description":"ok","schema":{"type":"object","properties":{"name":{"type":"string"}}}}}}}}}`
	for name, body := range map[string]string{"s.yaml": swagger2, "s.json": js} {
		s := mustLoad(t, name, body)
		m, ok := s.Find(httptest.NewRequest("GET", "/v2/pets/7", nil))
		if !ok || m.Path != "/pets/{id}" || m.Status != 200 {
			t.Fatalf("%s: match = %+v ok=%v", name, m, ok)
		}
		if _, ok := s.Find(httptest.NewRequest("GET", "/pets/7", nil)); ok {
			t.Errorf("%s: matched without the basePath", name)
		}
	}
}

func TestBasePathFromServers(t *testing.T) {
	cases := map[string]string{
		"servers: [{url: 'https://api.example.com/api/v3'}]":                                                    "/api/v3",
		"servers: [{url: '{protocol}://h/api/{v}', variables: {protocol: {default: https}, v: {default: v9}}}]": "/api/v9",
		"servers: [{url: 'https://api.example.com'}]":                                                           "/",
		"": "/",
	}
	for servers, wantPath := range cases {
		spec := "openapi: 3.0.3\ninfo: {title: t, version: '1'}\n" + servers + "\npaths:\n  /x:\n    get:\n      responses:\n        '200': {description: ok}\n"
		s := mustLoad(t, "b.yaml", spec)
		want := strings.TrimSuffix(wantPath, "/") + "/x"
		m, ok := s.Find(httptest.NewRequest("GET", want, nil))
		if !ok {
			t.Errorf("servers %q: %s did not match", servers, want)
			continue
		}
		if m.Status != 200 || m.Schema != nil || m.MediaType != "" {
			t.Errorf("servers %q: %+v", servers, m)
		}
	}
}

const respSpec = `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /created:
    post:
      responses:
        "404": {description: nope}
        "201":
          description: made
          content:
            application/json:
              schema: {type: object, properties: {id: {type: integer}}}
  /fallback:
    get:
      responses:
        "500": {description: boom}
        default:
          description: whatever
          content:
            application/json:
              schema: {type: string}
  /errors-only:
    get:
      responses:
        "500": {description: boom}
  /no-content:
    delete:
      responses:
        "204": {description: gone}
`

func TestFindPicksLowest2xxThenDefault(t *testing.T) {
	s := mustLoad(t, "r.yaml", respSpec)
	cases := []struct {
		method, path string
		status       int
		media        string
	}{
		{"POST", "/created", 201, "application/json"},
		{"GET", "/fallback", 200, "application/json"}, // "default" is not a number: status stays 200
		{"GET", "/errors-only", 200, ""},
		{"DELETE", "/no-content", 204, ""},
	}
	for _, c := range cases {
		m, ok := s.Find(httptest.NewRequest(c.method, c.path, nil))
		if !ok {
			t.Fatalf("%s %s: no match", c.method, c.path)
		}
		if m.Status != c.status || m.MediaType != c.media {
			t.Errorf("%s %s: status %d media %q, want %d %q", c.method, c.path, m.Status, m.MediaType, c.status, c.media)
		}
	}
	if _, ok := s.Find(httptest.NewRequest("GET", "/unknown", nil)); ok {
		t.Error("unknown path matched")
	}
	if _, ok := s.Find(httptest.NewRequest("PUT", "/created", nil)); ok {
		t.Error("unlisted method matched")
	}
}

func TestBodyNilWithoutSchemaOrExample(t *testing.T) {
	s := mustLoad(t, "r.yaml", respSpec)
	m, _ := s.Find(httptest.NewRequest("DELETE", "/no-content", nil))
	b, err := m.Body(httptest.NewRequest("DELETE", "/no-content", nil))
	if b != nil || err != nil {
		t.Errorf("body = %q, err = %v, want nothing", b, err)
	}
}

func TestExampleSources(t *testing.T) {
	spec := `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /media-example:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {type: object}
              example: {from: media}
  /schema-example:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {type: object, example: {from: schema}}
  /star:
    get:
      responses:
        "200":
          description: ok
          content:
            "*/*":
              schema: {type: object, example: {from: star}}
`
	s := mustLoad(t, "e.yaml", spec)
	for path, want := range map[string]string{"/media-example": "media", "/schema-example": "schema", "/star": "star"} {
		r := httptest.NewRequest("GET", path, nil)
		m, ok := s.Find(r)
		if !ok {
			t.Fatalf("%s: no match", path)
		}
		if m.MediaType != "application/json" {
			t.Errorf("%s: media type %q (*/* must be answered as application/json)", path, m.MediaType)
		}
		b, err := m.Body(r)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		json.Unmarshal(b, &got)
		if got["from"] != want {
			t.Errorf("%s: body %s, want from=%s", path, b, want)
		}
	}
}

const genSpec = `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /all:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  int_range: {type: integer, minimum: 5, maximum: 7}
                  int_fixed: {type: integer, minimum: 9, maximum: 9}
                  int_default: {type: integer}
                  num: {type: number}
                  flag: {type: boolean}
                  when: {type: string, format: date-time}
                  day: {type: string, format: date}
                  mail: {type: string, format: email}
                  id: {type: string, format: uuid}
                  link: {type: string, format: uri}
                  title: {type: string}
                  color: {type: string, enum: [red, green]}
                  tags: {type: array, minItems: 4, items: {type: string}}
                  anything_array: {type: array}
                  merged:
                    allOf:
                      - {type: object, properties: {a: {type: string}}}
                      - {type: object, properties: {b: {type: integer}}}
                  either:
                    oneOf:
                      - {type: object, properties: {first: {type: string}}}
                      - {type: object, properties: {second: {type: string}}}
                  maybe:
                    anyOf:
                      - {type: boolean}
`

func TestGeneratedBodyIsTypedAndStable(t *testing.T) {
	s := mustLoad(t, "g.yaml", genSpec)
	r := httptest.NewRequest("GET", "/all?x=1", nil)
	m, ok := s.Find(r)
	if !ok {
		t.Fatal("no match")
	}
	b1, err := m.Body(r)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := m.Body(httptest.NewRequest("GET", "/all?x=1", nil))
	if string(b1) != string(b2) {
		t.Error("the same URL gave different data")
	}
	b3, _ := m.Body(httptest.NewRequest("GET", "/all?x=2", nil))
	if string(b1) == string(b3) {
		t.Error("a different URL gave identical data (seed ignores the query)")
	}

	var got map[string]any
	if err := json.Unmarshal(b1, &got); err != nil {
		t.Fatalf("%v\n%s", err, b1)
	}
	if v := got["int_range"].(float64); v < 5 || v > 7 {
		t.Errorf("int_range = %v", v)
	}
	if got["int_fixed"].(float64) != 9 {
		t.Errorf("int_fixed = %v", got["int_fixed"])
	}
	if v := got["int_default"].(float64); v < 1 || v > 1000 {
		t.Errorf("int_default = %v", v)
	}
	if _, ok := got["num"].(float64); !ok {
		t.Errorf("num = %v", got["num"])
	}
	if _, ok := got["flag"].(bool); !ok {
		t.Errorf("flag = %v", got["flag"])
	}
	str := func(k string) string { v, _ := got[k].(string); return v }
	if v := str("when"); !strings.HasPrefix(v, "2026-") || !strings.HasSuffix(v, "T10:00:00Z") {
		t.Errorf("when = %q", v)
	}
	if v := str("day"); len(v) != len("2026-01-02") {
		t.Errorf("day = %q", v)
	}
	if v := str("mail"); !strings.HasSuffix(v, "@example.com") {
		t.Errorf("mail = %q", v)
	}
	if v := str("id"); len(v) != 36 || strings.Count(v, "-") != 4 {
		t.Errorf("id = %q", v)
	}
	if v := str("link"); !strings.HasPrefix(v, "https://example.com/") {
		t.Errorf("link = %q", v)
	}
	if v := str("title"); !strings.HasPrefix(v, "title-") {
		t.Errorf("title = %q (plain strings are named after the property)", v)
	}
	if c := str("color"); c != "red" && c != "green" {
		t.Errorf("color = %q, not from the enum", c)
	}
	if tags := got["tags"].([]any); len(tags) != 4 {
		t.Errorf("tags has %d items, want minItems 4", len(tags))
	}
	if arr := got["anything_array"].([]any); len(arr) < 2 || arr[0] != nil {
		t.Errorf("anything_array = %v", arr)
	}
	merged := got["merged"].(map[string]any)
	if merged["a"] == nil || merged["b"] == nil {
		t.Errorf("allOf not merged: %v", merged)
	}
	if either := got["either"].(map[string]any); either["first"] == nil || either["second"] != nil {
		t.Errorf("oneOf must use the first alternative: %v", either)
	}
	if _, ok := got["maybe"].(bool); !ok {
		t.Errorf("anyOf = %v", got["maybe"])
	}
}

func TestGenDepthLimitStopsRecursion(t *testing.T) {
	spec := `openapi: 3.0.3
info: {title: t, version: "1"}
paths:
  /tree:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {$ref: '#/components/schemas/Node'}
components:
  schemas:
    Node:
      type: object
      properties:
        name: {type: string}
        child: {$ref: '#/components/schemas/Node'}
`
	s := mustLoad(t, "t.yaml", spec)
	r := httptest.NewRequest("GET", "/tree", nil)
	m, _ := s.Find(r)
	b, err := m.Body(r)
	if err != nil {
		t.Fatal(err)
	}
	depth := 0
	var n map[string]any
	json.Unmarshal(b, &n)
	for n != nil {
		depth++
		n, _ = n["child"].(map[string]any)
	}
	if depth < 2 || depth > 8 {
		t.Errorf("recursive schema produced depth %d, want a small finite number", depth)
	}
}
