package resource

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestModifiers(t *testing.T) {
	for in, want := range map[string]string{
		"{{f|stem|title}}": "Deploy prod", "{{f|stem}}": "deploy-prod", "{{f|upper}}": ".GITHUB/WORKFLOWS/DEPLOY-PROD.YML", "{{f}}": ".github/workflows/deploy-prod.yml",
	} {
		if got := render(in, map[string]string{"f": ".github/workflows/deploy-prod.yml"}, 0, nil); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	item := map[string]any{"a": map[string]any{"n": 3.0}}
	if got := render("{{item.a.n}}", nil, 0, item); got != 3.0 {
		t.Errorf("whole {{item.x}} keeps the type: %#v", got)
	}
	if got := render("n={{item.a.n}}", nil, 0, item); got != "n=3" {
		t.Errorf("inline item: %#v", got)
	}
	if got := render("{{missing}}", nil, 0, nil); got != "{{missing}}" {
		t.Errorf("unknown var stays: %#v", got)
	}
}

func TestLifecycleValidation(t *testing.T) {
	for want, raw := range map[string]string{
		"valueMap x is not a fromBody var": `{"name":"r","collection":"/c","item":"/c/{seq}","valueMap":{"x":{"a":"b"}}}`,
		"actions[0]: needs method":         `{"name":"r","collection":"/c","item":"/c/{seq}","actions":[{"method":"PUT","path":"merge"}]}`,
		"listIn var {org}":                 `{"name":"r","collection":"/c","item":"/c/{seq}","listIn":"/o/{org}"}`,
		"requireParent var {p}":            `{"name":"r","collection":"/c","item":"/c/{seq}","requireParent":"/p/{p}"}`,
		"listWrap needs items":             `{"name":"r","collection":"/c","item":"/c/{seq}","listWrap":{"count":"n"}}`,
	} {
		var r Rule
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		if err := r.compile(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}
