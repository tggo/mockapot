package jsonpath

import (
	"encoding/json"
	"testing"
)

// FuzzFind: Valid and Find never panic on any expression or document, and
// they agree: a path Valid accepts is never an error in Find.
func FuzzFind(f *testing.F) {
	docs := []string{
		`{"a":{"b":[1,2,{"c":"x"}]},"list":[{"name":"n1"},{"name":"n2"}],"a b":1}`,
		`[1,[2,[3]],{"k":null}]`,
		`"str"`, `null`, `{}`, `[]`, `not json`,
	}
	paths := []string{
		"$", "$.a.b", "$['a b']", `$["a b"]`, "$.list[0]", "$.list[-1]", "$.list[*].name",
		"$..name", "$..c", "$.*", "$[*]", "$.a.b[2].c", "$..", "$.", "$[", "$[1:2]", "$[?(@.a)]",
		"a.b", "", "$.a[99999999999999999999]", "$['']", "$[' ']", "$..*",
	}
	for _, p := range paths {
		f.Add(p, docs[0])
	}
	for _, d := range docs {
		f.Add("$..name", d)
		f.Add("$[*]", d)
	}
	f.Fuzz(func(t *testing.T, path, doc string) {
		verr := Valid(path)
		var v any
		if json.Unmarshal([]byte(doc), &v) != nil {
			v = doc // still exercise Find on a plain string
		}
		out, err := Find(v, path)
		if (verr == nil) != (err == nil) {
			t.Fatalf("Valid=%v but Find err=%v for %q", verr, err, path)
		}
		if err != nil && out != nil {
			t.Fatalf("Find returned values with an error for %q", path)
		}
		for _, x := range out {
			_ = String(x)
		}
	})
}
