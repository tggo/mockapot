package stub

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"

	"github.com/antchfx/xpath"
	"github.com/tggo/mockapot/internal/jsonpath"
)

// BodyPattern is one WireMock bodyPatterns entry. Exactly one kind is set.
// All patterns of a request must match.
//
//	{"equalTo": "raw text"}           {"contains": "x"}      {"matches": "regex"}
//	{"equalToJson": {...}, "ignoreExtraElements": true, "ignoreArrayOrder": true}
//	{"matchesJsonPath": "$.name"}     (path selects something)
//	{"matchesJsonPath": {"expression": "$.name", "equalTo|contains|matches": "..."}}
//	{"graphqlOperation": "GetRepo"}   (mockapot: operationName, or the name in "query GetRepo {")
//	{"doesNotMatch": "regex"}
//	{"equalToXml": "<a><b>1</b></a>"}  (same elements, attributes and text; whitespace between tags ignored)
//	{"matchesXPath": "//b"}           {"matchesXPath": {"expression": "//b/text()", "equalTo|contains|matches|doesNotMatch": "..."}}
type BodyPattern struct {
	EqualTo      *string `json:"equalTo,omitempty"`
	Contains     *string `json:"contains,omitempty"`
	Matches      *string `json:"matches,omitempty"`
	DoesNotMatch *string `json:"doesNotMatch,omitempty"`

	EqualToXML   *string         `json:"equalToXml,omitempty"`
	MatchesXPath json.RawMessage `json:"matchesXPath,omitempty"`

	EqualToJSON         json.RawMessage `json:"equalToJson,omitempty"`
	IgnoreExtraElements bool            `json:"ignoreExtraElements,omitempty"`
	IgnoreArrayOrder    bool            `json:"ignoreArrayOrder,omitempty"`

	MatchesJSONPath json.RawMessage `json:"matchesJsonPath,omitempty"`

	GraphqlOperation *string `json:"graphqlOperation,omitempty"`
}

func (p BodyPattern) ok(body []byte) bool {
	switch {
	case p.Matches != nil:
		// (?s): "." also matches newlines, as in WireMock; bodies are multi-line.
		re, err := regexp.Compile("(?s)^(?:" + *p.Matches + ")$")
		return err == nil && re.Match(body)
	case p.DoesNotMatch != nil:
		re, err := regexp.Compile("(?s)^(?:" + *p.DoesNotMatch + ")$")
		return err == nil && !re.Match(body)
	case p.EqualToXML != nil:
		return equalXML(*p.EqualToXML, body)
	case len(p.MatchesXPath) > 0:
		expr, m, err := xpathArg(p.MatchesXPath)
		if err != nil {
			return false
		}
		vals, ok := xpathFind(body, expr)
		if !ok {
			return false
		}
		for _, v := range vals {
			if m == nil || m.ok(v) {
				return true
			}
		}
		return false
	case p.EqualTo != nil || p.Contains != nil:
		return Matcher{EqualTo: p.EqualTo, Contains: p.Contains}.ok(string(body))
	case len(p.EqualToJSON) > 0:
		want, err := expectedJSON(p.EqualToJSON)
		got, ok := jsonpath.Decode(body)
		return err == nil && ok && jsonEqual(want, got, p.IgnoreExtraElements, p.IgnoreArrayOrder)
	case len(p.MatchesJSONPath) > 0:
		doc, ok := jsonpath.Decode(body)
		if !ok {
			return false
		}
		expr, m, err := jsonPathArg(p.MatchesJSONPath)
		if err != nil {
			return false
		}
		vals, err := jsonpath.Find(doc, expr)
		if err != nil {
			return false
		}
		for _, v := range vals {
			if m == nil || m.ok(jsonpath.String(v)) {
				return true
			}
		}
		return false
	case p.GraphqlOperation != nil:
		return graphqlOperation(body) == *p.GraphqlOperation
	}
	return true
}

// patternKeys are the exact (case-sensitive) keys a body pattern may have.
var patternKeys = map[string]bool{
	"equalTo": true, "contains": true, "matches": true, "equalToJson": true,
	"ignoreExtraElements": true, "ignoreArrayOrder": true, "matchesJsonPath": true, "graphqlOperation": true,
	"doesNotMatch": true, "equalToXml": true, "matchesXPath": true,
}

// UnmarshalJSON rejects unknown keys (a typo such as "equalsToJson", or a
// WireMock matcher mockapot lacks such as "absent"): an unread key would
// leave an empty pattern that matches every body.
func (p *BodyPattern) UnmarshalJSON(b []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	for k := range keys {
		if !patternKeys[k] {
			return fmt.Errorf("bodyPatterns: unknown key %q (supported: equalTo, contains, matches, doesNotMatch, equalToJson, matchesJsonPath, equalToXml, matchesXPath, graphqlOperation)", k)
		}
	}
	type plain BodyPattern
	return json.Unmarshal(b, (*plain)(p))
}

// check reports a pattern that can never work (bad regex, bad JSON path) or
// that is not exactly one kind.
func (p BodyPattern) check() error {
	kinds := 0
	for _, set := range []bool{p.EqualTo != nil, p.Contains != nil, p.Matches != nil, p.DoesNotMatch != nil,
		len(p.EqualToJSON) > 0, len(p.MatchesJSONPath) > 0, p.GraphqlOperation != nil,
		p.EqualToXML != nil, len(p.MatchesXPath) > 0} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return fmt.Errorf("bodyPatterns: each pattern needs exactly one matcher, got %d", kinds)
	}
	if p.Matches != nil {
		if _, err := regexp.Compile(*p.Matches); err != nil {
			return fmt.Errorf("bodyPatterns matches: %w", err)
		}
	}
	if p.DoesNotMatch != nil {
		if _, err := regexp.Compile(*p.DoesNotMatch); err != nil {
			return fmt.Errorf("bodyPatterns doesNotMatch: %w", err)
		}
	}
	if p.EqualToXML != nil {
		if _, err := parseXML([]byte(*p.EqualToXML)); err != nil {
			return fmt.Errorf("bodyPatterns equalToXml: %w", err)
		}
	}
	if len(p.MatchesXPath) > 0 {
		expr, m, err := xpathArg(p.MatchesXPath)
		if err != nil {
			return err
		}
		if _, err := xpath.Compile(expr); err != nil {
			return fmt.Errorf("bodyPatterns matchesXPath: %w", err)
		}
		if err := m.checkRegex(); err != nil {
			return fmt.Errorf("matchesXPath: %w", err)
		}
	}
	if len(p.EqualToJSON) > 0 {
		if _, err := expectedJSON(p.EqualToJSON); err != nil {
			return fmt.Errorf("bodyPatterns equalToJson: %w", err)
		}
	}
	if len(p.MatchesJSONPath) > 0 {
		expr, m, err := jsonPathArg(p.MatchesJSONPath)
		if err != nil {
			return err
		}
		if err := jsonpath.Valid(expr); err != nil {
			return err
		}
		if m != nil && m.Matches != nil {
			if _, err := regexp.Compile(*m.Matches); err != nil {
				return fmt.Errorf("matchesJsonPath matches: %w", err)
			}
		}
		if err := m.checkRegex(); err != nil {
			return fmt.Errorf("matchesJsonPath: %w", err)
		}
	}
	return nil
}

// expectedJSON accepts both {"equalToJson": {...}} and WireMock's string form
// {"equalToJson": "{\"a\":1}"}.
func expectedJSON(raw json.RawMessage) (any, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if s, ok := v.(string); ok {
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			return nil, fmt.Errorf("string is not JSON: %w", err)
		}
	}
	return v, nil
}

func jsonPathArg(raw json.RawMessage) (string, *Matcher, error) {
	return exprArg(raw, "matchesJsonPath", "$.path")
}

// exprArg reads "expr" or {"expression": "expr", <one value matcher>} (the
// matchesJsonPath / matchesXPath forms). Without a matcher the expression
// only has to select something.
func exprArg(raw json.RawMessage, name, example string) (string, *Matcher, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	bad := fmt.Errorf("%s: want %q or {\"expression\": %q, \"equalTo\": ...}", name, example, example)
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return "", nil, bad
	}
	var expr string
	if json.Unmarshal(keys["expression"], &expr) != nil || expr == "" {
		return "", nil, bad
	}
	delete(keys, "expression")
	if len(keys) == 0 {
		return expr, nil, nil
	}
	rest, _ := json.Marshal(keys)
	var m Matcher
	if err := json.Unmarshal(rest, &m); err != nil {
		return "", nil, fmt.Errorf("%s: %w", name, err)
	}
	return expr, &m, nil
}

// jsonEqual compares want with got. With extra, got may have object keys that
// want does not. With anyOrder, arrays match as multisets.
func jsonEqual(want, got any, extra, anyOrder bool) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok || (!extra && len(g) != len(w)) {
			return false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok || !jsonEqual(wv, gv, extra, anyOrder) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		if !anyOrder {
			for i := range w {
				if !jsonEqual(w[i], g[i], extra, anyOrder) {
					return false
				}
			}
			return true
		}
		used := make([]bool, len(g))
	next:
		for _, wv := range w {
			for i, gv := range g {
				if !used[i] && jsonEqual(wv, gv, extra, anyOrder) {
					used[i] = true
					continue next
				}
			}
			return false
		}
		return true
	}
	return reflect.DeepEqual(want, got)
}

// gqlName finds the first named operation. Comments are stripped first, and
// it is not anchored, so a leading fragment definition does not hide it.
var (
	gqlName    = regexp.MustCompile(`\b(?:query|mutation|subscription)\s+([_A-Za-z][_0-9A-Za-z]*)`)
	gqlComment = regexp.MustCompile(`#[^\n]*`)
)

// graphqlOperation returns operationName, or the name of the first operation
// in "query": clients such as octokit send only the query text.
func graphqlOperation(body []byte) string {
	var b struct {
		OperationName string `json:"operationName"`
		Query         string `json:"query"`
	}
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	if b.OperationName != "" {
		return b.OperationName
	}
	q := gqlComment.ReplaceAllString(b.Query, "")
	if m := gqlName.FindStringSubmatch(q); m != nil {
		return m[1]
	}
	return ""
}
