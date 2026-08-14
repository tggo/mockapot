package server

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/preset"
	"github.com/tggo/mockapot/internal/proxy"
	"github.com/tggo/mockapot/internal/stub"
)

// vcase is one documented request against a vendor preset. want maps a dotted
// path in the JSON answer ("results.locator", "data.0.type") to its value;
// "!" means "any non-empty string" and nil means JSON null.
type vcase struct {
	preset, method, host, path string
	hdr                        map[string]string
	body                       string
	status                     int
	want                       map[string]any
	raw                        *string // exact body, for non-JSON answers
}

func s(v string) *string { return &v }

var (
	icAuth = map[string]string{"Authorization": "Bearer tok"}
	osAuth = map[string]string{"Authorization": "Key abc"}
	form   = map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
)

var vendorCases = []vcase{
	// Amplitude
	{"amplitude", "POST", "api2.amplitude.com", "/2/httpapi", nil, `{"api_key":"k","events":[{"user_id":"u","event_type":"e"}]}`, 200, map[string]any{"code": 200.0, "events_ingested": 1.0}, nil},
	{"amplitude", "POST", "api2.amplitude.com", "/2/httpapi", nil, `{"events":[]}`, 400, map[string]any{"error": "Request missing required field", "missing_field": "api_key"}, nil},
	{"amplitude", "POST", "api2.amplitude.com", "/batch", nil, `{"api_key":"k","events":[{"device_id":"d12345","event_type":"e"}]}`, 200, map[string]any{"code": 200.0}, nil},
	{"amplitude", "POST", "api2.amplitude.com", "/batch", nil, `{"events":[]}`, 400, map[string]any{"missing_field": "api_key"}, nil},
	{"amplitude", "POST", "api2.amplitude.com", "/identify", form, `api_key=k&identification=%7B%22user_id%22%3A%22u%22%7D`, 200, nil, s("success")},
	{"amplitude", "GET", "amplitude.com", "/api/2/usersearch?user=u1", nil, ``, 200, map[string]any{"matches.0.user_id": "u1", "type": "match_user_or_device_id"}, nil},
	{"amplitude", "GET", "amplitude.com", "/api/2/usersearch", nil, ``, 200, map[string]any{"type": "nomatch"}, nil},
	{"amplitude", "POST", "amplitude.com", "/api/2/deletions/users", nil, `{"user_ids":["user_1"],"requester":"dpo@example.com"}`, 200, map[string]any{"0.status": "staging", "0.amplitude_ids.0.requester": "dpo@example.com"}, nil},
	{"amplitude", "GET", "amplitude.com", "/api/2/deletions/users?start_day=2026-12-04&end_day=2027-01-03", nil, ``, 200, map[string]any{"0.status": "staging"}, nil},
	{"amplitude", "DELETE", "amplitude.com", "/api/2/deletions/users/1234567/2026-12-05", nil, ``, 200, map[string]any{"amplitude_id": 1234567.0}, nil},
	{"amplitude", "POST", "privacy.amplitude.com", "/api/user-deletions/org/42/requests", nil, `{"userIds":["user_1"]}`, 202, map[string]any{"requestId": "20000042"}, nil},
	{"amplitude", "POST", "privacy.amplitude.com", "/api/user-deletions/org/42/requests", nil, `{}`, 400, map[string]any{"error": "at least one amplitudeId or userId must be provided"}, nil},
	{"amplitude", "GET", "privacy.amplitude.com", "/api/user-deletions/org/42/requests/20000042", nil, ``, 200, map[string]any{"requestId": "20000042", "status": "DONE", "idStatus.0.status": "NOT_FOUND"}, nil},
	{"amplitude", "GET", "privacy.amplitude.com", "/api/user-deletions/org/42/requests", nil, ``, 200, map[string]any{"0.requestId": "20000042"}, nil},

	// AppsFlyer
	{"appsflyer", "POST", "api3.appsflyer.com", "/inappevent/id123456789", map[string]string{"authentication": "key"}, `{"appsflyer_id":"1-2","eventName":"af_purchase","eventValue":""}`, 200, nil, s("OK")},
	{"appsflyer", "POST", "api3.appsflyer.com", "/inappevent/id123456789", nil, `{"eventName":"af_purchase"}`, 400, nil, s("appsflyer_id is a mandatory field")},
	{"appsflyer", "POST", "hq1.appsflyer.com", "/api/gdpr/v1/opendsr_requests", nil, `{"subject_request_id":"a7551968-d5d6","subject_request_type":"erasure"}`, 201, map[string]any{"subject_request_id": "a7551968-d5d6", "received_time": "!"}, nil},
	{"appsflyer", "POST", "hq1.appsflyer.com", "/api/gdpr/v1/opendsr_requests", nil, `{"subject_request_type":"erasure"}`, 400, map[string]any{"error.code": 400.0, "error.af_gdpr_code": "e313"}, nil},
	{"appsflyer", "GET", "hq1.appsflyer.com", "/api/gdpr/v1/opendsr_requests/a7551968-d5d6", nil, ``, 200, map[string]any{"subject_request_id": "a7551968-d5d6", "request_status": "pending"}, nil},
	{"appsflyer", "POST", "hq1.appsflyer.com", "/api/gdpr/v1/stub", nil, `{"subject_request_id":"t-1","subject_request_type":"access"}`, 201, map[string]any{"subject_request_id": "t-1"}, nil},
	{"appsflyer", "POST", "hq1.appsflyer.com", "/api/gdpr/v1/stub", nil, `{}`, 400, map[string]any{"error.af_gdpr_code": "e313"}, nil},
	{"appsflyer", "GET", "hq1.appsflyer.com", "/api/gdpr/v1/stub/t-1", nil, ``, 200, map[string]any{"subject_request_id": "t-1", "request_status": "pending"}, nil},

	// eSputnik
	{"esputnik", "POST", "esputnik.com", "/api/v1/contact", nil, `{"channels":[{"type":"email","value":"a@b.c"}]}`, 200, map[string]any{"id": 1001234.0}, nil},
	{"esputnik", "GET", "esputnik.com", "/api/v1/contact/42", nil, ``, 200, map[string]any{"id": "42", "channels.0.type": "email"}, nil},
	{"esputnik", "DELETE", "esputnik.com", "/api/v1/contact?externalCustomerId=AB12770&erase=true", nil, ``, 200, nil, s("")},
	{"esputnik", "POST", "esputnik.com", "/api/v1/contacts", nil, `{"contacts":[{"channels":[{"type":"email","value":"a@b.c"}]}],"dedupeOn":"email"}`, 200, map[string]any{"asyncSessionId": "!"}, nil},
	{"esputnik", "POST", "esputnik.com", "/api/v3/event", nil, `{"eventTypeKey":"welcome","keyValue":"a@b.c","params":{"email":"a@b.c"}}`, 200, nil, s("")},
	{"esputnik", "POST", "esputnik.com", "/api/v1/event", nil, `{"eventTypeKey":"welcome","keyValue":"a@b.c"}`, 200, nil, s("")},
	{"esputnik", "POST", "esputnik.com", "/api/v1/message/email", nil, `{"from":"x@y.z","subject":"s","htmlText":"<p>h</p>","emails":["a@b.c"]}`, 200, map[string]any{"results.locator": "a@b.c", "results.status": "OK", "results.requestId": "!"}, nil},
	{"esputnik", "POST", "esputnik.com", "/api/v1/message/2345678/smartsend", nil, `{"recipients":[{"locator":"d@e.f"}],"email":true}`, 200, map[string]any{"results.locator": "d@e.f", "results.status": "OK"}, nil},

	// Google Analytics Admin + Measurement Protocol
	{"google-analytics-admin", "GET", "analyticsadmin.googleapis.com", "/v1beta/properties/1000", nil, ``, 200, map[string]any{"name": "properties/1000", "propertyType": "PROPERTY_TYPE_ORDINARY"}, nil},
	{"google-analytics-admin", "GET", "analyticsadmin.googleapis.com", "/v1beta/properties?filter=parent:accounts/1000", nil, ``, 200, map[string]any{"properties.0.name": "properties/1000"}, nil},
	{"google-analytics-admin", "GET", "analyticsadmin.googleapis.com", "/v1beta/properties", nil, ``, 400, map[string]any{"error.status": "INVALID_ARGUMENT"}, nil},
	{"google-analytics-admin", "POST", "analyticsadmin.googleapis.com", "/v1alpha/properties/1000:submitUserDeletion", nil, `{"userId":"u1"}`, 200, map[string]any{"deletionRequestTime": "!"}, nil},
	{"google-analytics-admin", "POST", "www.google-analytics.com", "/mp/collect?measurement_id=G-1&api_secret=s", nil, `{"client_id":"c","events":[{"name":"login"}]}`, 204, nil, s("")},
	{"google-analytics-admin", "POST", "www.google-analytics.com", "/debug/mp/collect?measurement_id=G-1&api_secret=s", nil, `{"client_id":"c","events":[{"name":"login"}]}`, 200, map[string]any{"validationMessages": []any{}}, nil},

	// Intercom
	{"intercom", "POST", "api.intercom.io", "/contacts", icAuth, `{"role":"user","email":"ann@example.com","name":"Ann","external_id":"e1"}`, 200, map[string]any{"type": "contact", "id": "!", "email": "ann@example.com", "name": "Ann", "external_id": "e1", "role": "user"}, nil},
	{"intercom", "GET", "api.intercom.io", "/contacts/abc123", icAuth, ``, 200, map[string]any{"type": "contact", "id": "abc123", "tags.url": "/contacts/abc123/tags"}, nil},
	{"intercom", "PUT", "api.intercom.io", "/contacts/abc123", icAuth, `{"name":"Ann B"}`, 200, map[string]any{"id": "abc123", "name": "Ann B"}, nil},
	{"intercom", "DELETE", "api.intercom.io", "/contacts/abc123", icAuth, ``, 200, map[string]any{"id": "abc123", "deleted": true}, nil},
	{"intercom", "GET", "api.intercom.io", "/contacts", icAuth, ``, 200, map[string]any{"type": "list", "data.0.type": "contact"}, nil},
	{"intercom", "POST", "api.intercom.io", "/contacts/search", icAuth, `{"query":{"field":"email","operator":"=","value":"zed@example.com"}}`, 200, map[string]any{"type": "list", "total_count": 1.0, "data.0.email": "zed@example.com"}, nil},
	{"intercom", "POST", "api.intercom.io", "/contacts/search", icAuth, `{"query":{"operator":"AND","value":[{"field":"created_at","operator":">","value":"1306054154"}]},"pagination":{"per_page":5}}`, 200, map[string]any{"type": "list", "data.0.type": "contact"}, nil},
	{"intercom", "POST", "api.intercom.io", "/events", icAuth, `{"event_name":"invited-friend","created_at":1671028894,"user_id":"314159"}`, 202, nil, s("")},
	{"intercom", "GET", "api.intercom.io", "/conversations", icAuth, ``, 200, map[string]any{"type": "conversation.list", "conversations.0.type": "conversation"}, nil},
	{"intercom", "GET", "api.intercom.io", "/conversations/471", icAuth, ``, 200, map[string]any{"type": "conversation", "id": "471"}, nil},
	{"intercom", "GET", "api.intercom.io", "/contacts/abc123", nil, ``, 401, map[string]any{"type": "error.list", "errors.0.code": "unauthorized"}, nil},

	// OneSignal
	{"onesignal", "POST", "api.onesignal.com", "/notifications", osAuth, `{"app_id":"app1","contents":{"en":"hi"},"included_segments":["Subscribed Users"]}`, 200, map[string]any{"id": "!", "external_id": nil}, nil},
	{"onesignal", "POST", "api.onesignal.com", "/notifications", osAuth, `{"app_id":"app1","contents":{"en":"hi"},"included_segments":["Subscribed Users"],"idempotency_key":"11111111-2222-3333-4444-555555555555"}`, 200, map[string]any{"id": "!", "external_id": "11111111-2222-3333-4444-555555555555"}, nil},
	{"onesignal", "POST", "api.onesignal.com", "/notifications", osAuth, `{"app_id":"app1","included_segments":["Subscribed Users"]}`, 400, map[string]any{"errors.0": "Message Notifications must have English language content"}, nil},
	{"onesignal", "GET", "api.onesignal.com", "/notifications/msg-1?app_id=app1", osAuth, ``, 200, map[string]any{"id": "msg-1", "app_id": "app1", "remaining": 0.0}, nil},
	{"onesignal", "POST", "api.onesignal.com", "/apps/app1/users", osAuth, `{"identity":{"external_id":"u1"},"subscriptions":[{"type":"Email","token":"a@b.c"}]}`, 200, map[string]any{"identity.external_id": "u1", "identity.onesignal_id": "!"}, nil},
	{"onesignal", "GET", "api.onesignal.com", "/apps/app1/users/by/external_id/u1", osAuth, ``, 200, map[string]any{"identity.external_id": "u1", "subscriptions.0.app_id": "app1"}, nil},
	{"onesignal", "PATCH", "api.onesignal.com", "/apps/app1/users/by/external_id/u1", osAuth, `{"properties":{"tags":{"a":"b"}}}`, 202, map[string]any{"properties.language": "en"}, nil},
	{"onesignal", "POST", "api.onesignal.com", "/apps/app1/users/by/external_id/u1/subscriptions", osAuth, `{"subscription":{"type":"Email","token":"a@b.c"}}`, 200, nil, s("{}")},
	{"onesignal", "PATCH", "api.onesignal.com", "/apps/app1/subscriptions/sub-1", osAuth, `{"subscription":{"type":"Email","token":"a@b.c","enabled":false}}`, 200, nil, s("{}")},
}

func vendorServer(t *testing.T, name string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	_, err := preset.Apply(name, dir, false)
	must(t, err)
	st, err := stub.Open(dir)
	must(t, err)
	jr, _ := journal.New(100, "")
	srv := &Server{Stubs: st, Journal: jr}
	srv.Init(false, "")
	st.SetLatency(0) // the stubs carry lognormal delays; not wanted in unit tests
	return srv, dir
}

// walk follows "a.b.0.c" through decoded JSON.
func walk(v any, path string) (any, bool) {
	for _, k := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = x[k]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(k)
			if err != nil || i >= len(x) {
				return nil, false
			}
			v = x[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func check(t *testing.T, label string, c vcase, code int, body string) {
	t.Helper()
	if code != c.status {
		t.Errorf("%s: status %d, want %d: %s", label, code, c.status, body)
		return
	}
	if c.raw != nil && body != *c.raw {
		t.Errorf("%s: body %q, want %q", label, body, *c.raw)
	}
	if c.want == nil {
		return
	}
	var doc any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Errorf("%s: body is not JSON: %q", label, body)
		return
	}
	for path, want := range c.want {
		got, ok := walk(doc, path)
		switch {
		case !ok:
			t.Errorf("%s: %s missing in %s", label, path, body)
		case want == "!":
			if g, _ := got.(string); g == "" {
				t.Errorf("%s: %s is empty in %s", label, path, body)
			}
		case fmt.Sprint(got) != fmt.Sprint(want):
			t.Errorf("%s: %s = %v, want %v", label, path, got, want)
		}
	}
}

// Every documented request, in the two ways a service reaches the preset:
// with the vendor's host (proxy mode) and under /<preset>/ on any host.
func TestVendorPresets(t *testing.T) {
	servers := map[string]*Server{}
	for _, c := range vendorCases {
		srv, ok := servers[c.preset]
		if !ok {
			srv, _ = vendorServer(t, c.preset)
			servers[c.preset] = srv
		}
		for _, form := range []string{"host", "path"} {
			target, host := c.path, c.host
			if form == "path" {
				target, host = "/"+c.preset+c.path, "example.com"
			}
			r := httptest.NewRequest(c.method, target, strings.NewReader(c.body))
			r.Host = host
			for k, v := range c.hdr {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			check(t, fmt.Sprintf("%s %s %s (%s)", c.preset, c.method, c.path, form), c, w.Code, w.Body.String())
		}
	}
	for _, n := range []string{"amplitude", "appsflyer", "esputnik", "google-analytics-admin", "intercom", "onesignal"} {
		if servers[n] == nil {
			t.Errorf("preset %s has no test case", n)
		}
	}
}

// The vendor host pins a stub: the same path for another host is not served.
func TestVendorPresetHostPinned(t *testing.T) {
	srv, _ := vendorServer(t, "intercom")
	r := httptest.NewRequest("GET", "/contacts/abc", nil)
	r.Host = "api.example.com"
	r.Header.Set("Authorization", "Bearer x")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("other host: %d %s", w.Code, w.Body.String())
	}
}

// Every written file names its public doc page, an estimated latency and a
// source line; a second apply changes nothing.
func TestVendorPresetFiles(t *testing.T) {
	for _, name := range []string{"amplitude", "appsflyer", "esputnik", "google-analytics-admin", "intercom", "onesignal"} {
		dir := t.TempDir()
		wrote, err := preset.Apply(name, dir, false)
		must(t, err)
		if len(wrote) < 12 {
			t.Errorf("%s: only %d files", name, len(wrote))
		}
		if again, _ := preset.Apply(name, dir, false); len(again) != 0 {
			t.Errorf("%s: second apply wrote %v", name, again)
		}
		var twins int
		for _, f := range wrote {
			if strings.HasSuffix(f, "-path.json") {
				twins++
			}
			raw, err := os.ReadFile(f)
			must(t, err)
			var m struct {
				Name     string `json:"name"`
				Metadata struct {
					Docs   string `json:"docs"`
					Source string `json:"source"`
				} `json:"metadata"`
				Request struct {
					Host string `json:"host"`
				} `json:"request"`
				Response struct {
					Delay *struct {
						Type   string  `json:"type"`
						Median float64 `json:"median"`
					} `json:"delayDistribution"`
				} `json:"response"`
			}
			must(t, json.Unmarshal(raw, &m))
			base := filepath.Base(f)
			if !strings.HasPrefix(m.Metadata.Docs, "https://") {
				t.Errorf("%s: metadata.docs = %q", base, m.Metadata.Docs)
			}
			if m.Metadata.Source != "public vendor docs, written for mockapot" || !strings.HasPrefix(m.Name, name+" preset: ") {
				t.Errorf("%s: name %q, source %q", base, m.Name, m.Metadata.Source)
			}
			if m.Response.Delay == nil || m.Response.Delay.Type != "lognormal" || m.Response.Delay.Median <= 0 {
				t.Errorf("%s: no lognormal delay", base)
			}
			if strings.HasSuffix(base, "-path.json") == (m.Request.Host != "") {
				t.Errorf("%s: host pin %q on the wrong variant", base, m.Request.Host)
			}
		}
		if twins*2 != len(wrote) {
			t.Errorf("%s: %d files, %d twins", name, len(wrote), twins)
		}
	}
}

// Chaos is the vendor's documented rate-limit answer. x100 turns every 1 %
// rule into a certain one.
func TestVendorPresetChaos(t *testing.T) {
	find := func(preset, method, path string) vcase {
		for _, c := range vendorCases {
			if c.preset == preset && c.method == method && c.path == path {
				return c
			}
		}
		t.Fatalf("no case %s %s %s", preset, method, path)
		return vcase{}
	}
	cases := []struct {
		vcase
		code   int
		header [2]string
		inBody string
	}{
		{find("amplitude", "POST", "/2/httpapi"), 429, [2]string{}, `"eps_threshold":30`},
		{find("amplitude", "POST", "/batch"), 429, [2]string{}, `"eps_threshold":1000`},
		{find("esputnik", "POST", "/api/v1/contact"), 429, [2]string{}, `System limit reached`},
		{find("google-analytics-admin", "GET", "/v1beta/properties/1000"), 429, [2]string{}, `RESOURCE_EXHAUSTED`},
		{find("intercom", "POST", "/events"), 429, [2]string{"X-RateLimit-Remaining", "0"}, `rate_limit_exceeded`},
		{find("onesignal", "GET", "/notifications/msg-1?app_id=app1"), 429, [2]string{"Retry-After", "5"}, `API rate limit exceeded`},
	}
	for _, c := range cases {
		srv, _ := vendorServer(t, c.preset)
		srv.Stubs.SetChaos(100)
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		r.Host = c.host
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.inBody) {
			t.Errorf("%s %s: %d %s", c.preset, c.path, w.Code, w.Body.String())
		}
		if c.header[0] != "" && w.Header().Get(c.header[0]) != c.header[1] {
			t.Errorf("%s %s: header %s = %q", c.preset, c.path, c.header[0], w.Header().Get(c.header[0]))
		}
	}
}

// Proxy mode with the Intercom preset: the client keeps api.intercom.io, goes
// through mockapot, trusts its CA, and gets a list-shaped search answer.
func TestProxyIntercomPreset(t *testing.T) {
	dir := t.TempDir()
	_, err := preset.Apply("intercom", dir, false)
	must(t, err)
	st, err := stub.Open(dir)
	must(t, err)
	ca, err := proxy.LoadOrCreate(filepath.Join(dir, "ca"))
	must(t, err)
	srv := &Server{Stubs: st, CA: ca}
	srv.Init(false, "")
	st.SetLatency(0)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.PEM) {
		t.Fatal("CA PEM does not parse")
	}
	pu, _ := url.Parse(ts.URL)
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: pool}}}

	req, _ := http.NewRequest("POST", "https://api.intercom.io/contacts/search",
		strings.NewReader(`{"query":{"field":"email","operator":"=","value":"ann@example.com"}}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	must(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out struct {
		Type string           `json:"type"`
		Data []map[string]any `json:"data"`
	}
	must(t, json.Unmarshal(b, &out))
	if resp.StatusCode != 200 || out.Type != "list" || len(out.Data) != 1 || out.Data[0]["email"] != "ann@example.com" {
		t.Fatalf("search through the proxy: %d %s", resp.StatusCode, b)
	}
	e := srv.Journal.List("", 1)[0]
	if e.Host != "api.intercom.io" || e.Source != "stub" || !strings.HasPrefix(e.Mapping, "intercom-contacts-search") {
		t.Fatalf("journal: %+v", e)
	}
}
