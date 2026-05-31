package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tggo/mockapot/internal/llm"
)

// statefulLLM plays the model: "done" once the history shows an approve,
// "pending" before. It records every prompt it was sent.
type statefulLLM struct {
	mu      sync.Mutex
	prompts []string
}

func (f *statefulLLM) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &req)
		user := req.Messages[len(req.Messages)-1].Content
		f.mu.Lock()
		f.prompts = append(f.prompts, user)
		n := len(f.prompts)
		f.mu.Unlock()
		_, hist, _ := strings.Cut(user, "Earlier requests")
		hist, _, _ = strings.Cut(hist, "CURRENT request")
		status := "pending"
		if strings.Contains(hist, "POST /orders/7/approve") {
			status = "done"
		}
		reply := `{"status":200,"headers":{},"body":{"id":7,"status":"` + status + `","call":` + string(rune('0'+n)) + `}}`
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func promptServer(t *testing.T, f *statefulLLM, cache bool) *Server {
	t.Helper()
	c := "false"
	if cache {
		c = "true"
	}
	s := stubServer(t,
		`{"group": "order-7", "request": {"method": "GET", "urlPath": "/orders/7"},
		  "response": {"prompt": "Order 7. status is pending until POST /orders/7/approve succeeded, then done.", "cache": `+c+`}}`,
		`{"group": "order-7", "request": {"method": "POST", "urlPath": "/orders/7/approve"}, "response": {"status": 204}}`)
	c2, err := llm.FromEnv(func(k string) string {
		return map[string]string{"LLM_BASE_URL": f.server(t).URL, "LLM_API_KEY": "k", "LLM_MODEL": "m"}[k]
	}, "")
	must(t, err)
	s.LLM = c2
	s.Init(true, "")
	return s
}

func status(t *testing.T, s *Server) string {
	t.Helper()
	rr := call(s, "GET", "/orders/7", "", nil)
	var b struct{ Status string }
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &b) != nil {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	return b.Status
}

func TestPromptStubFollowsGroupHistory(t *testing.T) {
	f := &statefulLLM{}
	s := promptServer(t, f, false)
	if st := status(t, s); st != "pending" {
		t.Fatalf("before approve: %s", st)
	}
	if rr := call(s, "POST", "/orders/7/approve", "", nil); rr.Code != 204 {
		t.Fatalf("approve: %d", rr.Code)
	}
	if st := status(t, s); st != "done" {
		t.Fatalf("after approve: %s", st)
	}
	// The model saw the prompt, the earlier GET and the approve, in order.
	last := f.prompts[len(f.prompts)-1]
	for _, want := range []string{"Order 7. status is pending", "GET /orders/7 → 200", "POST /orders/7/approve → 204", "CURRENT request (at "} {
		if !strings.Contains(last, want) {
			t.Errorf("prompt lacks %q:\n%s", want, last)
		}
	}
	e := s.Journal.List("", 1)[0]
	if e.Source != "llm" || !strings.Contains(e.Detail, "prompt stub, 2 earlier request(s) in group order-7") {
		t.Fatalf("journal: %s %s", e.Source, e.Detail)
	}
	if files := s.Stubs.Len(); files != 2 {
		t.Fatalf("a prompt answer must not be saved: %d stubs", files)
	}
}

// cache: true — the same history and request reuse the answer; a new history asks again.
func TestPromptStubCache(t *testing.T) {
	f := &statefulLLM{}
	s := promptServer(t, f, true)
	status(t, s)
	s.Journal.Clear()
	status(t, s) // same (empty) history, same request
	if len(f.prompts) != 1 {
		t.Fatalf("cache: %d LLM calls, want 1", len(f.prompts))
	}
	if !strings.HasSuffix(s.Journal.List("", 1)[0].Detail, ", cached") {
		t.Fatal("cached answer not marked")
	}
	status(t, s) // history now has one GET: a new question
	if len(f.prompts) != 2 {
		t.Fatalf("new history must ask again: %d calls", len(f.prompts))
	}
}

func TestPromptStubNeedsLLM(t *testing.T) {
	s := stubServer(t, `{"request": {"urlPath": "/p"}, "response": {"prompt": "anything"}}`)
	rr := call(s, "GET", "/p", "", nil)
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), "-llm") {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if rr := do(s, "POST", "/__admin/mappings", `{"request":{"urlPath":"/q"},"response":{"prompt":"x","body":"y"}}`); rr.Code != 400 {
		t.Fatalf("prompt + body must be refused: %d", rr.Code)
	}
}
