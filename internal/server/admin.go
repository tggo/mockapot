package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"time"
)

//go:embed ui
var uiFiles embed.FS

// adminRoutes is the control API (for the dashboard and for agents) and the UI.
//
//	GET    /__admin/status                  mode, counters, specs, llm config
//	GET    /__admin/requests?source=&limit= journal, newest first
//	GET    /__admin/requests/{id}           one entry with headers and bodies
//	DELETE /__admin/requests                clear the in-memory journal
//	GET    /__admin/events                  live journal (Server-Sent Events)
//	GET    /__admin/mappings                all stubs in match order
//	POST   /__admin/mappings                add a stub (WireMock JSON body)
//	DELETE /__admin/mappings/{file}         delete a stub file
//	POST   /__admin/reload                  re-read mappings/ from disk
//	PUT    /__admin/config                  {"llm": bool, "hint": "..."}
func (s *Server) adminRoutes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /__admin/status", func(w http.ResponseWriter, r *http.Request) {
		on, hint := s.Config()
		specs := []string{}
		for _, sp := range s.Specs {
			specs = append(specs, sp.Name)
		}
		mode := "mock"
		if s.Target != nil {
			mode = "record → " + s.Target.String()
		}
		writeJSON(w, 200, map[string]any{
			"mode": mode, "uptimeSec": int(time.Since(s.start).Seconds()),
			"mappings": s.Stubs.Len(), "specs": specs,
			"llm":    map[string]any{"configured": s.LLM != nil, "on": on, "hint": hint, "model": s.model()},
			"counts": s.Journal.Counts(),
		})
	})

	mux.HandleFunc("GET /__admin/requests", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 100
		}
		writeJSON(w, 200, s.Journal.List(r.URL.Query().Get("source"), limit))
	})
	mux.HandleFunc("GET /__admin/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if e := s.Journal.Get(id); e != nil {
			writeJSON(w, 200, e)
			return
		}
		writeJSON(w, 404, map[string]string{"error": "no such request (journal keeps the last 500)"})
	})
	mux.HandleFunc("DELETE /__admin/requests", func(w http.ResponseWriter, r *http.Request) {
		s.Journal.Clear()
		writeJSON(w, 200, map[string]string{"ok": "journal cleared"})
	})

	mux.HandleFunc("GET /__admin/events", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		ch := s.Journal.Subscribe()
		defer s.Journal.Unsubscribe(ch)
		fmt.Fprint(w, ": hello\n\n")
		fl.Flush()
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
			case e := <-ch:
				b, _ := json.Marshal(e)
				fmt.Fprintf(w, "data: %s\n\n", b)
			}
			fl.Flush()
		}
	})

	mux.HandleFunc("GET /__admin/mappings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.Stubs.List())
	})
	mux.HandleFunc("POST /__admin/mappings", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		path, err := s.Stubs.Add("api", raw)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 201, map[string]string{"file": baseName(path)})
	})
	mux.HandleFunc("DELETE /__admin/mappings/{file}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Stubs.Delete(r.PathValue("file")); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"deleted": r.PathValue("file")})
	})
	mux.HandleFunc("POST /__admin/reload", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Stubs.Reload(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]int{"mappings": s.Stubs.Len()})
	})

	mux.HandleFunc("PUT /__admin/config", func(w http.ResponseWriter, r *http.Request) {
		var c struct {
			LLM  *bool   `json:"llm"`
			Hint *string `json:"hint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if c.LLM != nil && *c.LLM && s.LLM == nil {
			writeJSON(w, 409, map[string]string{"error": "LLM not configured: start with CERBER_URL and CERBER_API_KEY"})
			return
		}
		s.cfgMu.Lock()
		if c.LLM != nil {
			s.llmOn = *c.LLM
		}
		if c.Hint != nil {
			s.llmHint = *c.Hint
		}
		s.cfgMu.Unlock()
		on, hint := s.Config()
		writeJSON(w, 200, map[string]any{"llm": on, "hint": hint})
	})

	sub, _ := fs.Sub(uiFiles, "ui")
	mux.Handle("GET /__ui/", http.StripPrefix("/__ui/", http.FileServerFS(sub)))
	mux.HandleFunc("GET /__ui", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/__ui/", http.StatusFound)
	})
	return mux
}

func (s *Server) model() string {
	if s.LLM == nil {
		return ""
	}
	return s.LLM.Model
}
