package stub

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/antchfx/xmlquery"
	"github.com/antchfx/xpath"
)

// xmlNode is an element reduced to what equalToXml compares: name (with
// namespace), attributes in any order, trimmed text, children in order.
type xmlNode struct {
	name  xml.Name
	attrs []xml.Attr
	text  string
	kids  []*xmlNode
}

// parseXML reads one XML document. Comments, processing instructions and
// whitespace between elements are ignored.
func parseXML(b []byte) (*xmlNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(b))
	var root *xmlNode
	var stack []*xmlNode
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xmlNode{name: t.Name, attrs: append([]xml.Attr(nil), t.Attr...)}
			sort.Slice(n.attrs, func(i, j int) bool {
				a, b := n.attrs[i].Name, n.attrs[j].Name
				return a.Space+" "+a.Local < b.Space+" "+b.Local
			})
			if len(stack) > 0 {
				p := stack[len(stack)-1]
				p.kids = append(p.kids, n)
			} else if root == nil {
				root = n
			} else {
				return nil, fmt.Errorf("more than one root element")
			}
			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("no element")
	}
	return root, nil
}

func (a *xmlNode) equal(b *xmlNode) bool {
	if a.name != b.name || strings.TrimSpace(a.text) != strings.TrimSpace(b.text) ||
		len(a.attrs) != len(b.attrs) || len(a.kids) != len(b.kids) {
		return false
	}
	for i := range a.attrs {
		if a.attrs[i] != b.attrs[i] {
			return false
		}
	}
	for i := range a.kids {
		if !a.kids[i].equal(b.kids[i]) {
			return false
		}
	}
	return true
}

func equalXML(want string, body []byte) bool {
	w, err := parseXML([]byte(want))
	if err != nil {
		return false
	}
	g, err := parseXML(body)
	return err == nil && w.equal(g)
}

// xpathFind returns the string value of every node the expression selects
// (or the value of an expression such as count(//x)); ok is false when body
// is not XML.
func xpathFind(body []byte, expr string) ([]string, bool) {
	doc, err := xmlquery.Parse(bytes.NewReader(body))
	if err != nil || doc.FirstChild == nil {
		return nil, false
	}
	e, err := xpath.Compile(expr)
	if err != nil {
		return nil, false
	}
	switch v := e.Evaluate(xmlquery.CreateXPathNavigator(doc)).(type) {
	case *xpath.NodeIterator:
		var out []string
		for v.MoveNext() {
			out = append(out, v.Current().Value())
		}
		return out, true
	case bool:
		if v {
			return []string{"true"}, true
		}
		return nil, true
	case float64:
		return []string{fmt.Sprint(v)}, true
	case string:
		return []string{v}, true
	}
	return nil, true
}

// xpathArg accepts "//x" and {"expression": "//x", "equalTo": ...}.
func xpathArg(raw json.RawMessage) (string, *Matcher, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil, nil
	}
	var o struct {
		Expression string `json:"expression"`
		Matcher
	}
	if err := json.Unmarshal(raw, &o); err != nil || o.Expression == "" {
		return "", nil, fmt.Errorf("matchesXPath: want \"//path\" or {\"expression\": \"//path\", \"equalTo\": ...}")
	}
	if o.EqualTo == nil && o.Contains == nil && o.Matches == nil && o.DoesNotMatch == nil {
		return o.Expression, nil, nil
	}
	return o.Expression, &o.Matcher, nil
}

// checkRegex reports a bad matches or doesNotMatch regex (nil m is fine).
func (m *Matcher) checkRegex() error {
	if m == nil {
		return nil
	}
	for _, r := range []*string{m.Matches, m.DoesNotMatch} {
		if r != nil {
			if _, err := regexp.Compile(*r); err != nil {
				return err
			}
		}
	}
	return nil
}
