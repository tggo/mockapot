package mockapot

import (
	"net/url"
	"strings"
	"testing"
)

// shareByte reports whether a and b have a byte in common.
func shareByte(a, b string) bool { return strings.ContainsAny(a, b) && a != "" && b != "" }

// FuzzRedact: hide never leaves the secret in the text, and reveal undoes
// hide. Both promises hold for placeholders that cannot be confused with the
// text, so inputs where the placeholder shares a byte with the value (or its
// URL-escaped forms), already occurs in the text, or starts or ends with a byte
// the text has (two fragments around a hidden value could join into it) are
// skipped. Reveal always writes
// the raw value, so text that held an URL-escaped form comes back unescaped
// (the recorded answer is served with the real value); those inputs are
// skipped for the round trip too.
func FuzzRedact(f *testing.F) {
	secret := "ghp_s3cr3t+/="
	for _, s := range []string{
		`{"key":"` + secret + `","user":"a"}`,
		"/login?token=" + url.QueryEscape(secret),
		"/login/" + url.PathEscape("a b/c") + "?x=1",
		"Bearer " + secret,
		"plain text", "", secret + secret, "a" + secret + "b",
	} {
		f.Add(s, secret, "<redacted:TOKEN>")
		f.Add(s, "a b/c", "{{TOKEN}}")
	}
	f.Fuzz(func(t *testing.T, s, value, placeholder string) {
		if value == "" || placeholder == "" {
			t.Skip() // Redact ignores both
		}
		pairs := [][2]string{{value, placeholder}}
		forms := []string{value, url.QueryEscape(value), url.PathEscape(value)}
		for _, v := range forms {
			if shareByte(v, placeholder) || strings.Contains(placeholder, v) {
				t.Skip()
			}
		}
		out := hide(s, pairs)
		for _, v := range forms {
			if strings.Contains(out, v) {
				t.Fatalf("hide(%q) = %q still holds %q", s, out, v)
			}
		}

		if strings.Contains(s, placeholder) {
			t.Skip()
		}
		for _, v := range forms[1:] {
			if v != value && strings.Contains(s, v) {
				t.Skip()
			}
		}
		if strings.ContainsAny(s, placeholder[:1]+placeholder[len(placeholder)-1:]) {
			t.Skip() // the text around a value could join into the placeholder: "0/=" + "/"→"00" gives "000="
		}
		if back := reveal(out, pairs); back != s {
			t.Fatalf("reveal(hide(%q)) = %q (hidden: %q, value %q, placeholder %q)", s, back, out, value, placeholder)
		}
	})
}
