package server

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

	"github.com/tggo/mockapot/internal/journal"
	"github.com/tggo/mockapot/internal/stub"
)

var webhookClient = &http.Client{Transport: upstream, Timeout: 30 * time.Second}

// sendWebhooks makes each call after its delay, in order, and journals it as
// source "webhook" (status 0 and the error in detail when it failed). No retries.
func (s *Server) sendWebhooks(calls []stub.WebhookCall, mapping string) {
	for _, c := range calls {
		time.Sleep(c.Delay)
		s.sendWebhook(c, mapping)
	}
}

func (s *Server) sendWebhook(c stub.WebhookCall, mapping string) {
	start := time.Now()
	e := &journal.Entry{
		Time: start, Method: c.Method, URI: c.URL, Remote: "mockapot",
		ReqHeaders: redact(c.Headers, s.LogSecrets), ReqSize: len(c.Body),
		Source: "webhook", Mapping: mapping, Detail: "webhook → " + c.URL,
	}
	if u, err := url.Parse(c.URL); err == nil {
		e.Host = u.Host
	}
	e.ReqBody, e.ReqBodyEnc = journal.Body(c.Body)
	defer func() {
		e.DurationMS = ms(time.Since(start))
		s.Journal.Add(e)
		log.Printf("%-4s %d %s %s %.0fms %s %s", e.Source, e.Status, e.Method, e.URI, e.DurationMS, e.Mapping, e.Detail)
	}()

	req, err := http.NewRequest(c.Method, c.URL, bytes.NewReader(c.Body))
	if err != nil {
		e.Detail = "webhook: " + err.Error()
		return
	}
	req.Header = c.Headers
	resp, err := webhookClient.Do(req)
	if err != nil {
		e.Detail = "webhook failed: " + err.Error()
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, journal.MaxBody+1))
	e.Status, e.RespHeaders, e.RespSize = resp.StatusCode, redact(resp.Header, s.LogSecrets), len(b)
	e.Truncated = len(b) > journal.MaxBody || len(c.Body) > journal.MaxBody
	e.RespBody, e.RespBodyEnc = journal.Body(b)
}
