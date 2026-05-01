// Package server answers each request from the first source that can:
//
//  1. a stub (WireMock mapping file)            — hand-written or recorded
//  2. an OpenAPI operation, if Mode is "spec"   — example / schema data
//  3. the LLM (Haiku via cerber), if enabled    — invented, then SAVED as a stub
//  4. 404 with a JSON explanation
//
// With an OpenAPI match and the LLM enabled, the LLM answers instead of the
// schema generator, but is handed the schema so its body still fits it.
//
// In record mode (Target set) unmatched requests are proxied to the real API
// and the answer is saved as a stub instead.
package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"

	"github.com/tggo/mockopot/internal/llm"
	"github.com/tggo/mockopot/internal/oas"
	"github.com/tggo/mockopot/internal/stub"
)

type Server struct {
	Stubs   *stub.Store
	Specs   []*oas.Spec
	LLM     *llm.Client // nil = off
	LLMHint string
	Target  *url.URL // non-nil = record mode

	llmMu sync.Mutex // one LLM call at a time: identical requests wait and hit the saved stub
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/__admin/reload" {
		if err := s.Stubs.Reload(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		fmt.Fprintf(w, "%d mappings\n", s.Stubs.Len())
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(body))

	if m := s.Stubs.Find(r); m != nil {
		s.log(r, "stub", m.File())
		if err := s.Stubs.Write(w, m); err != nil {
			http.Error(w, err.Error(), 500)
		}
		return
	}
	if s.Target != nil {
		s.record(w, r, body)
		return
	}
	match := s.findSpec(r)
	if s.LLM != nil {
		s.fromLLM(w, r, body, match)
		return
	}
	if match != nil {
		s.fromSpec(w, r, match)
		return
	}
	s.log(r, "miss", "")
	writeJSON(w, http.StatusNotFound, map[string]string{
		"mockopot": "no stub, no OpenAPI operation, LLM off",
		"request":  r.Method + " " + r.URL.RequestURI(),
	})
}

func (s *Server) findSpec(r *http.Request) *oas.Match {
	for _, sp := range s.Specs {
		if m, ok := sp.Find(r); ok {
			return m
		}
	}
	return nil
}

func (s *Server) fromSpec(w http.ResponseWriter, r *http.Request, m *oas.Match) {
	s.log(r, "spec", m.Spec.Name+" "+m.Path)
	b, err := m.Body(r)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if b == nil {
		w.WriteHeader(m.Status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(m.Status)
	w.Write(b)
}

func (s *Server) fromLLM(w http.ResponseWriter, r *http.Request, body []byte, match *oas.Match) {
	s.llmMu.Lock()
	defer s.llmMu.Unlock()
	// Another request may have created the stub while we waited.
	if m := s.Stubs.Find(r); m != nil {
		s.log(r, "stub", m.File())
		s.Stubs.Write(w, m)
		return
	}
	in := llm.Input{Method: r.Method, URI: r.URL.RequestURI(), Body: string(body), Hint: s.LLMHint,
		Headers: map[string]string{"Host": r.Host}}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		in.Headers["Content-Type"] = ct
	}
	if match != nil && match.Schema != nil {
		sch, _ := json.Marshal(match.Schema)
		in.Schema = string(sch)
	}
	out, err := s.LLM.Respond(r.Context(), in)
	if err != nil {
		log.Printf("llm: %v", err)
		if match != nil { // the spec can still answer
			s.fromSpec(w, r, match)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"mockopot": "llm failed: " + err.Error()})
		return
	}
	m := &stub.Mapping{
		Name:     "llm " + r.Method + " " + r.URL.RequestURI(),
		Request:  stub.Request{Method: r.Method, URL: r.URL.RequestURI()},
		Response: stub.Response{Status: out.Status, Headers: out.Headers},
	}
	if len(out.Body) > 0 && string(out.Body) != "null" {
		m.Response.JSONBody = out.Body
	}
	path, err := s.Stubs.Save("llm", m)
	if err != nil {
		log.Printf("save: %v", err)
	}
	s.log(r, "llm", path)
	s.Stubs.Write(w, m)
}

// record proxies to the real API and saves the answer as a stub.
func (s *Server) record(w http.ResponseWriter, r *http.Request, body []byte) {
	rp := httputil.NewSingleHostReverseProxy(s.Target)
	base := rp.Director
	rp.Director = func(q *http.Request) { base(q); q.Host = s.Target.Host; q.Header.Del("Accept-Encoding") }
	rp.ModifyResponse = func(resp *http.Response) error {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		m := &stub.Mapping{
			Name:     "rec " + r.Method + " " + r.URL.RequestURI(),
			Request:  stub.Request{Method: r.Method, URL: r.URL.RequestURI()},
			Response: stub.Response{Status: resp.StatusCode, Headers: map[string]string{}},
		}
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			m.Response.Headers["Content-Type"] = ct
		}
		if json.Valid(b) && strings.Contains(resp.Header.Get("Content-Type"), "json") {
			m.Response.JSONBody = b
		} else {
			m.Response.Body = string(b)
		}
		path, err := s.Stubs.Save("rec", m)
		if err != nil {
			log.Printf("save: %v", err)
		}
		s.log(r, "rec", path)
		return nil
	}
	rp.ServeHTTP(w, r)
}

func (s *Server) log(r *http.Request, src, detail string) {
	log.Printf("%-4s %s %s  %s", src, r.Method, r.URL.RequestURI(), detail)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
