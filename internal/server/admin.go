package server

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tggo/mockapot/internal/llm"
	"github.com/tggo/mockapot/internal/resource"
	"github.com/tggo/mockapot/internal/stub"
	"io"
	"io/fs"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"
)

//go:embed llms.md
var llmsMD string

// [[ ]] delimiters: the guide itself shows {{...}} response templates.
var llmsTmpl = template.Must(template.New("llms").Delims("[[", "]]").Parse(llmsMD))

// guide serves llms.md with this instance's live values filled in.
func (s *Server) guide(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	on, hint := s.Config()
	llm := "not configured (start with " + llm.EnvHelp + ")"
	if s.LLM != nil {
		llm = "configured, **off** (`PUT /__admin/config {\"llm\":true}` to turn on)"
		if on {
			llm = "**on**, model `" + s.LLM.Model + "`"
			if hint != "" {
				llm += ", hint: " + hint
			}
		}
	}
	specs := "none"
	if len(s.Specs) > 0 {
		names := []string{}
		for _, sp := range s.Specs {
			names = append(names, "`"+sp.Name+"`")
		}
		specs = strings.Join(names, ", ")
	}
	counts := s.Journal.Counts()
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{}
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, counts[k]))
	}
	cnt := "none yet"
	if len(parts) > 0 {
		cnt = strings.Join(parts, " · ")
	}
	mode := s.Mode()
	if s.Target != nil || s.RecordProxied {
		mode = "**" + mode + "**: unknown requests go to real APIs and are saved"
	}
	var buf bytes.Buffer
	err := llmsTmpl.Execute(&buf, map[string]any{
		"Base": scheme + "://" + r.Host, "Mode": mode, "JournalSize": s.Journal.Size(), "LLM": llm, "Specs": specs,
		"Stubs": s.Stubs.Len(), "Counts": cnt,
	})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Write(buf.Bytes())
}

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
//	GET    /__admin/resources               stateful rules and the items created so far
//	POST   /__admin/resources[?mode=]       add a rule, saved to resources.json; a taken name is 409
//	                                         unless mode=replace (drop the old) or mode=append (another route, same items)
//	DELETE /__admin/resources[?git=true]    forget every created item (and the pushed git repos)
//	GET    /__admin/git                     git mode and the bare repos kept by -git-store
//	DELETE /__admin/git                     delete those bare repos
//	PUT    /__admin/config                  {"llm": bool, "hint": "..."}
//	GET    /llm.md, /llms.md                guide for agents (live values filled in)
func (s *Server) adminRoutes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /__admin/ca.pem", func(w http.ResponseWriter, r *http.Request) {
		if s.CA == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy mode is off: start with -proxy"})
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Header().Set("Content-Disposition", `attachment; filename="mockapot-ca.pem"`)
		w.Write(s.CA.PEM)
	})
	mux.HandleFunc("GET /__admin/status", func(w http.ResponseWriter, r *http.Request) {
		on, hint := s.Config()
		specs := []string{}
		for _, sp := range s.Specs {
			specs = append(specs, sp.Name)
		}
		writeJSON(w, 200, map[string]any{
			"mode": s.Mode(), "proxy": s.CA != nil, "readOnly": s.Serve && s.AdminToken == "", "serve": s.Serve, "latency": stub.LatencyName(s.Stubs.Latency()), "chaos": stub.ChaosName(s.Stubs.Chaos()), "uptimeSec": int(time.Since(s.start).Seconds()),
			"mappings": s.Stubs.Len(), "specs": specs, "resources": s.resourceNames(),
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
	s.verifyRoutes(mux)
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

	// Latency factor for every stub delay: off | real | x<N>.
	mux.HandleFunc("GET /__admin/latency", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"latency": stub.LatencyName(s.Stubs.Latency())})
	})
	mux.HandleFunc("POST /__admin/latency", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Latency string `json:"latency"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]string{"error": `want {"latency": "off" | "real" | "x3"}`})
			return
		}
		if req.Latency == "" {
			writeJSON(w, 400, map[string]string{"error": `want {"latency": "off" | "real" | "x3"}`})
			return
		}
		f, err := stub.ParseLatency(req.Latency)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		s.Stubs.SetLatency(f)
		writeJSON(w, 200, map[string]string{"latency": stub.LatencyName(f)})
	})
	// Chaos factor for every stub's chaos rules: off | on | x<N>, optional seed.
	mux.HandleFunc("GET /__admin/chaos", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"chaos": stub.ChaosName(s.Stubs.Chaos())})
	})
	mux.HandleFunc("POST /__admin/chaos", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Chaos *string `json:"chaos"`
			Seed  *uint64 `json:"seed"`
		}
		want := `want {"chaos": "off" | "on" | "x3", "seed": 42}, at least one of them`
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (req.Chaos == nil && req.Seed == nil) {
			writeJSON(w, 400, map[string]string{"error": want})
			return
		}
		f := s.Stubs.Chaos() // seed alone keeps the current factor
		if req.Chaos != nil {
			if *req.Chaos == "" {
				writeJSON(w, 400, map[string]string{"error": want})
				return
			}
			var err error
			if f, err = stub.ParseChaos(*req.Chaos); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		}
		if req.Seed != nil {
			s.Stubs.SeedChaos(*req.Seed)
		}
		s.Stubs.SetChaos(f)
		writeJSON(w, 200, map[string]string{"chaos": stub.ChaosName(f)})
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
		if ch == nil {
			http.Error(w, "too many open dashboards", http.StatusServiceUnavailable)
			return
		}
		defer s.Journal.Unsubscribe(ch)
		fmt.Fprint(w, ": hello\n\n")
		fl.Flush()
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-s.stopping():
				return // shutting down: a dashboard must not hold the process open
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
	mux.HandleFunc("GET /__admin/resources", func(w http.ResponseWriter, r *http.Request) {
		if s.Res == nil {
			writeJSON(w, 200, resource.Snapshot{Rules: []*resource.Rule{}, Items: map[string]map[string]any{}})
			return
		}
		writeJSON(w, 200, s.Res.Snapshot())
	})
	mux.HandleFunc("POST /__admin/resources", func(w http.ResponseWriter, r *http.Request) {
		var rule resource.Rule
		if err := json.NewDecoder(r.Body).Decode(&rule); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if s.Res == nil {
			writeJSON(w, 409, map[string]string{"error": "no resource store"})
			return
		}
		mode := r.URL.Query().Get("mode")
		if mode != "" && mode != "replace" && mode != "append" {
			writeJSON(w, 400, map[string]string{"error": "mode is replace or append"})
			return
		}
		if err := s.Res.Add(&rule, mode); errors.Is(err, resource.ErrExists) {
			writeJSON(w, 409, map[string]string{"error": fmt.Sprintf("resource rule %q exists", rule.Name),
				"hint": "?mode=append adds this rule as another route to the same items (e.g. a template generate endpoint next to POST /orgs/{o}/repos); ?mode=replace drops the old rule"})
			return
		} else if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 201, map[string]string{"name": rule.Name})
	})
	mux.HandleFunc("DELETE /__admin/resources", func(w http.ResponseWriter, r *http.Request) {
		if s.Res != nil {
			s.Res.Reset()
		}
		out := map[string]any{"reset": true}
		if r.URL.Query().Get("git") == "true" && s.Git != nil { // also the pushed repos
			n, err := s.Git.Reset()
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			out["gitRepos"] = n
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /__admin/git", func(w http.ResponseWriter, r *http.Request) {
		repos, mode := []string{}, "off"
		if s.Git != nil {
			repos, mode = s.Git.List(), "sink"
			if s.Git.Root != "" {
				mode = "store"
			}
		}
		writeJSON(w, 200, map[string]any{"mode": mode, "repos": repos})
	})
	mux.HandleFunc("DELETE /__admin/git", func(w http.ResponseWriter, r *http.Request) {
		n := 0
		if s.Git != nil {
			var err error
			if n, err = s.Git.Reset(); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, map[string]int{"deleted": n})
	})

	mux.HandleFunc("POST /__admin/reload", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Stubs.Reload(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if s.Res != nil {
			if err := s.Res.Reload(); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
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
			writeJSON(w, 409, map[string]string{"error": "LLM not configured: start with " + llm.EnvHelp})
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

	s.sessionRoutes(mux)
	mux.HandleFunc("GET /llm.md", s.guide)
	mux.HandleFunc("GET /llms.md", s.guide)
	mux.HandleFunc("GET /__admin/llms.md", s.guide)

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

func (s *Server) resourceNames() []string {
	if s.Res == nil {
		return []string{}
	}
	if n := s.Res.Names(); n != nil {
		return n
	}
	return []string{}
}
