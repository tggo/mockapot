package stub

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Webhooks, the WireMock form: after the stub's response is sent, mockapot
// calls another URL, e.g. a Stripe event to the service under test.
//
//	"serveEventListeners": [{
//	  "name": "webhook",
//	  "parameters": {
//	    "method": "POST",
//	    "url": "http://localhost:3000/webhooks/stripe",
//	    "headers": {"Content-Type": "application/json"},
//	    "body": "{\"type\":\"checkout.session.completed\",\"id\":\"{{jsonPath request.body '$.id'}}\"}",
//	    "delay": {"type": "fixed", "milliseconds": 500}
//	  }
//	}]
//
// url, headers and body are always templated with the original request (the
// helpers in template.go); jsonBody may replace body. delay is
// {"type":"fixed","milliseconds":N} or {"type":"uniform","lower":N,"upper":M}.

type Listener struct {
	Name       string  `json:"name"` // only "webhook"
	Parameters Webhook `json:"parameters"`
}

type Webhook struct {
	Method   string            `json:"method,omitempty"` // default POST
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     string            `json:"body,omitempty"`
	JSONBody json.RawMessage   `json:"jsonBody,omitempty"`
	Delay    *WebhookDelay     `json:"delay,omitempty"`
}

type WebhookDelay struct {
	Type         string `json:"type"` // fixed | uniform
	Milliseconds int    `json:"milliseconds,omitempty"`
	Lower        int    `json:"lower,omitempty"`
	Upper        int    `json:"upper,omitempty"`
}

// WebhookCall is one webhook rendered for a request, ready to send.
type WebhookCall struct {
	Method  string
	URL     string
	Headers http.Header
	Body    []byte
	Delay   time.Duration
}

func (l Listener) check() error {
	if l.Name != "webhook" {
		return fmt.Errorf("serveEventListeners: unknown listener %q (only \"webhook\")", l.Name)
	}
	w := l.Parameters
	if w.URL == "" {
		return fmt.Errorf("webhook: url is required")
	}
	if !strings.Contains(w.URL, "{{") {
		if u, err := url.Parse(w.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("webhook url: want http(s)://host/path, got %q", w.URL)
		}
	}
	if w.Body != "" && len(w.JSONBody) > 0 {
		return fmt.Errorf("webhook: body and jsonBody are exclusive")
	}
	if d := w.Delay; d != nil {
		switch {
		case d.Type == "fixed" && d.Milliseconds >= 0:
		case d.Type == "uniform" && d.Lower >= 0 && d.Upper >= d.Lower:
		default:
			return fmt.Errorf(`webhook delay: want {"type":"fixed","milliseconds":N} or {"type":"uniform","lower":N,"upper":M}`)
		}
	}
	return nil
}

// Webhooks renders m's webhooks for the request r (with its body). It runs
// before the response goroutine moves on, while the request is still valid.
func (m *Mapping) Webhooks(r *http.Request, body []byte) []WebhookCall {
	var out []WebhookCall
	t := &tctx{r: r, body: body}
	for _, l := range m.ServeEventListeners {
		if l.Name != "webhook" {
			continue
		}
		w := l.Parameters
		c := WebhookCall{Method: strings.ToUpper(w.Method), URL: t.render(w.URL, noEscape), Headers: http.Header{}}
		if c.Method == "" {
			c.Method = http.MethodPost
		}
		for k, v := range w.Headers {
			c.Headers.Set(k, t.render(v, noEscape))
		}
		if len(w.JSONBody) > 0 {
			var buf bytes.Buffer
			if json.Compact(&buf, w.JSONBody) != nil {
				buf.Reset()
				buf.Write(w.JSONBody)
			}
			c.Body = []byte(t.render(buf.String(), jsonEscape))
			if c.Headers.Get("Content-Type") == "" {
				c.Headers.Set("Content-Type", "application/json")
			}
		} else {
			c.Body = []byte(t.render(w.Body, noEscape))
		}
		if d := w.Delay; d != nil {
			ms := d.Milliseconds
			if d.Type == "uniform" {
				ms = d.Lower
				if d.Upper > d.Lower {
					n, _ := rand.Int(rand.Reader, big.NewInt(int64(d.Upper-d.Lower+1)))
					ms += int(n.Int64())
				}
			}
			c.Delay = time.Duration(ms) * time.Millisecond
		}
		out = append(out, c)
	}
	return out
}
