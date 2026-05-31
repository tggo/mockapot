package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tggo/mockapot/internal/llm"
	"github.com/tggo/mockapot/internal/stub"
)

// Prompt stubs: instead of WireMock scenarios (a state machine in JSON), the
// stub describes its behaviour in words and the LLM answers each request from
// that description plus the recent requests of the stub's group.
//
//	{"group": "order-7", "request": {"method": "GET", "urlPath": "/orders/7"},
//	 "response": {"prompt": "status is pending until POST /orders/7/approve succeeded, then done", "cache": true}}
//
// Nothing is saved: the answer follows the history. Requests of one group run
// one at a time so each sees the one before it.

const (
	promptHistory = 20      // earlier requests shown to the model
	promptClip    = 2 << 10 // bytes of each body shown
)

// promptCache keeps answers of stubs with "cache": true, keyed by everything
// the model saw, so a test run that repeats itself gets the same answers.
var promptCache sync.Map // string → *llm.Output

func (s *Server) fromPrompt(w http.ResponseWriter, r *http.Request, body []byte, m *stub.Mapping, out *outcome) {
	out.source, out.mapping = "llm", baseName(m.File())
	if on, _ := s.Config(); !on || s.LLM == nil {
		out.source, out.detail = "error", "prompt stub needs the LLM"
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"mockapot": "stub " + out.mapping + " answers with the LLM (response.prompt): start mockapot with -llm and keep the LLM switch on"})
		return
	}
	group := m.Group
	if group == "" {
		group = out.mapping
	}
	unlock := s.llmLocks.lock("prompt group " + group)
	defer unlock()

	_, hint := s.Config()
	in := llm.PromptInput{Prompt: m.Response.Prompt, Now: time.Now().UTC().Format(time.RFC3339), History: s.promptHistory(s.Stubs.GroupFiles(m)),
		Input: llm.Input{Method: r.Method, URI: r.URL.RequestURI(), Body: clip(string(body)), Hint: hint, Headers: map[string]string{}}}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		in.Headers["Content-Type"] = ct
	}
	out.detail = fmt.Sprintf("prompt stub, %d earlier request(s) in group %s", len(in.History), group)

	var res *llm.Output
	key := ""
	if m.Response.Cache {
		// Times are left out of the key: a rerun of the same test must hit.
		k := in
		k.Now, k.History = "", append([]llm.Exchange(nil), in.History...)
		for i := range k.History {
			k.History[i].Time = ""
		}
		raw, _ := json.Marshal(k)
		sum := sha256.Sum256(raw)
		key = hex.EncodeToString(sum[:])
		if v, ok := promptCache.Load(key); ok {
			res = v.(*llm.Output)
			out.detail += ", cached"
		}
	}
	if res == nil {
		t := time.Now()
		var err error
		res, err = s.LLM.RespondPrompt(r.Context(), in)
		out.llmMS = ms(time.Since(t))
		if err != nil {
			out.source, out.detail = "error", "llm failed: "+err.Error()
			writeJSON(w, http.StatusBadGateway, map[string]string{"mockapot": out.detail})
			return
		}
		if key != "" {
			promptCache.Store(key, res)
		}
	}
	answer := &stub.Mapping{Response: stub.Response{Status: res.Status, Headers: res.Headers}}
	if len(res.Body) > 0 && string(res.Body) != "null" {
		answer.Response.JSONBody = res.Body
	}
	s.Stubs.Write(w, r, body, answer)
}

// promptHistory is the last promptHistory journal entries answered by one of
// files, oldest first.
func (s *Server) promptHistory(files map[string]bool) []llm.Exchange {
	var h []llm.Exchange
	for _, e := range s.Journal.All() {
		if !files[e.Mapping] || e.Source == "webhook" || e.Source == "error" {
			continue
		}
		x := llm.Exchange{Time: e.Time.UTC().Format(time.RFC3339), Method: e.Method, URI: e.URI, Status: e.Status}
		if e.ReqBodyEnc == "" {
			x.Body = clip(e.ReqBody)
		}
		if e.RespBodyEnc == "" {
			x.Response = clip(e.RespBody)
		}
		h = append(h, x)
	}
	if len(h) > promptHistory {
		h = h[len(h)-promptHistory:]
	}
	return h
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > promptClip {
		return s[:promptClip] + "…(cut)"
	}
	return s
}
