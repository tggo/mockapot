package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tggo/mockapot/internal/llm"
)

// fakeLLM answers like an OpenAI-compatible or Anthropic endpoint after a delay.
func fakeLLM(t *testing.T, delay time.Duration, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(delay)
		reply := `{"status":200,"headers":{},"body":{"ok":true}}`
		switch r.URL.Path {
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer k" {
				t.Errorf("openai auth: %q", r.Header.Get("Authorization"))
			}
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
		case "/v1/messages":
			if r.Header.Get("x-api-key") != "k" {
				t.Errorf("anthropic auth: %q", r.Header.Get("x-api-key"))
			}
			json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]string{"type": "text", "text": reply}}})
		default:
			t.Errorf("path %s", r.URL.Path)
		}
	}))
}

func TestLLMParallelPerKeyAndProviders(t *testing.T) {
	for _, env := range []map[string]string{
		{"LLM_BASE_URL": "", "LLM_API_KEY": "k", "LLM_MODEL": "m"},
		{"ANTHROPIC_BASE_URL": "", "ANTHROPIC_API_KEY": "k"},
	} {
		var calls atomic.Int32
		f := fakeLLM(t, 300*time.Millisecond, &calls)
		for k := range env {
			if env[k] == "" {
				env[k] = f.URL
			}
		}
		c, err := llm.FromEnv(func(k string) string { return env[k] }, "")
		must(t, err)
		s := setup(t)
		s.LLM = c
		s.Init(true, "")

		// Five different endpoints at once: parallel, not 5 x 300 ms.
		t0 := time.Now()
		var wg sync.WaitGroup
		for i := range 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if w := do(s, "GET", fmt.Sprintf("/things/%d", i), ""); w.Code != 200 {
					t.Errorf("%s: %d %s", c.Provider, w.Code, w.Body.String())
				}
			}()
		}
		wg.Wait()
		if d := time.Since(t0); d > 900*time.Millisecond {
			t.Errorf("%s: 5 different requests took %s, serialised", c.Provider, d)
		}
		// Five identical requests at once: one LLM call, the rest hit its stub.
		calls.Store(0)
		for range 5 {
			wg.Add(1)
			go func() { defer wg.Done(); do(s, "GET", "/same", "") }()
		}
		wg.Wait()
		if n := calls.Load(); n != 1 {
			t.Errorf("%s: identical requests made %d LLM calls, want 1", c.Provider, n)
		}
		f.Close()
	}
	if c, err := llm.FromEnv(func(string) string { return "" }, ""); c != nil || err != nil {
		t.Errorf("nothing configured: %v %v", c, err)
	}
	if _, err := llm.FromEnv(func(k string) string { return map[string]string{"LLM_BASE_URL": "http://x"}[k] }, ""); err == nil {
		t.Error("openai-compatible without a model must fail")
	}
}
