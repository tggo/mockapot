package jsonpath

import "testing"

func TestFind(t *testing.T) {
	doc, _ := Decode([]byte(`{"name":"hello-static","owner":{"login":"betterme-dev"},
	  "tags":["a","b","c"],"files":[{"path":"x.go"},{"path":"y.go"}],"odd key":1,"n":null}`))
	cases := map[string]string{
		"$.name":          "hello-static",
		"$.owner.login":   "betterme-dev",
		"$['odd key']":    "1",
		"$.tags[0]":       "a",
		"$.tags[-1]":      "c",
		"$.files[1].path": "y.go",
		"$.files[*].path": `["x.go","y.go"]`,
		"$..path":         `["x.go","y.go"]`,
		"$.owner":         `{"login":"betterme-dev"}`,
		"$.n":             "",
		"$.missing":       "<none>",
		"$.tags[9]":       "<none>",
	}
	for path, want := range cases {
		vals, err := Find(doc, path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		got := "<none>"
		if len(vals) == 1 {
			got = String(vals[0])
		} else if len(vals) > 1 {
			got = String(vals)
		}
		if got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	for _, bad := range []string{"name", "$.a[?(@.x)]", "$.a[1:2]", "$.", "$["} {
		if Valid(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
