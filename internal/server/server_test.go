package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tggo/mockapot/internal/oas"
	"github.com/tggo/mockapot/internal/stub"
)

const petsSpec = `openapi: 3.0.3
info: {title: pets, version: "1"}
servers: [{url: "https://api.example.com/v1"}]
paths:
  /pets:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: array
                items:
                  type: object
                  required: [id, name]
                  properties:
                    id: {type: integer, minimum: 1, maximum: 99}
                    name: {type: string}
                    born: {type: string, format: date}
  /pets/{id}:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              example: {id: 7, name: Jasper}
`

const swagger2 = `swagger: "2.0"
info: {title: s2, version: "1"}
basePath: /api
paths:
  /ping:
    get:
      produces: [application/json]
      responses:
        "200":
          description: ok
          schema: {type: object, properties: {ok: {type: boolean}}}
`

func setup(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "mappings"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "specs"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "user.json"), []byte(`{
	  "request": {"method": "GET", "urlPath": "/users/1"},
	  "response": {"status": 200, "jsonBody": {"id": 1, "name": "stub user"}}
	}`), 0o644))
	// A stub also overrides the spec for the same path.
	must(t, os.WriteFile(filepath.Join(dir, "mappings", "pet9.json"), []byte(`{
	  "request": {"method": "GET", "url": "/v1/pets/9"},
	  "response": {"status": 404, "body": "gone"}
	}`), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "specs", "pets.yaml"), []byte(petsSpec), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "specs", "s2.yaml"), []byte(swagger2), 0o644))

	st, err := stub.Open(dir)
	must(t, err)
	s := &Server{Stubs: st}
	for _, f := range []string{"pets.yaml", "s2.yaml"} {
		sp, err := oas.Load(filepath.Join(dir, "specs", f))
		must(t, err)
		s.Specs = append(s.Specs, sp)
	}
	s.Init(false, "")
	return s
}

func get(s *Server, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// S1
func TestStubWins(t *testing.T) {
	s := setup(t)
	w := get(s, "/users/1")
	if w.Code != 200 || w.Body.String() != `{"id":1,"name":"stub user"}` {
		t.Fatalf("got %d %q", w.Code, w.Body.String())
	}
	if w := get(s, "/v1/pets/9"); w.Code != 404 || w.Body.String() != "gone" {
		t.Fatalf("stub must beat spec: %d %q", w.Code, w.Body.String())
	}
}

// S2
func TestSpecSchema(t *testing.T) {
	s := setup(t)
	w := get(s, "/v1/pets")
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var pets []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
		Born string `json:"born"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &pets))
	if len(pets) < 2 {
		t.Fatalf("want ≥2 pets, got %s", w.Body.String())
	}
	for _, p := range pets {
		if p.ID < 1 || p.ID > 99 || p.Name == "" || len(p.Born) != 10 {
			t.Fatalf("pet does not fit schema: %+v", p)
		}
	}
	if again := get(s, "/v1/pets"); again.Body.String() != w.Body.String() {
		t.Fatal("same URL must give the same data")
	}
}

func TestSpecExample(t *testing.T) {
	w := get(setup(t), "/v1/pets/3")
	var p map[string]any
	must(t, json.Unmarshal(w.Body.Bytes(), &p))
	if p["name"] != "Jasper" {
		t.Fatalf("want the spec example, got %s", w.Body.String())
	}
}

func TestSwagger2(t *testing.T) {
	w := get(setup(t), "/api/ping")
	var p map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if _, ok := p["ok"].(bool); !ok {
		t.Fatalf("want {ok: bool}, got %s", w.Body.String())
	}
}

func TestMiss(t *testing.T) {
	if w := get(setup(t), "/nothing"); w.Code != 404 {
		t.Fatalf("got %d", w.Code)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
