// Package llm asks a model to invent a plausible HTTP response for a request
// nothing else could answer. It speaks Anthropic /v1/messages (Anthropic,
// cerber) or OpenAI /v1/chat/completions (anything compatible); see env.go.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	URL      string // base, without /v1
	Key      string
	Model    string
	Format   Format
	Provider string // for status: cerber, anthropic, openai-compatible
	HTTP     *http.Client
}

// Format is the wire protocol of the endpoint.
type Format int

const (
	Anthropic Format = iota // POST /v1/messages
	OpenAI                  // POST /v1/chat/completions
)

func New(url, key, model string) *Client {
	return &Client{
		URL:      strings.TrimSuffix(strings.TrimRight(url, "/"), "/v1"),
		Key:      key,
		Model:    model,
		Provider: "anthropic",
		HTTP:     &http.Client{Timeout: 90 * time.Second, Transport: transport},
	}
}

// Input is what the model sees about the request.
type Input struct {
	Method, URI string
	Headers     map[string]string // only the interesting ones
	Body        string
	Schema      string // response JSON schema from the spec, if any
	Hint        string // free text: what API this is (from -llm-hint)
	Status      int    // status the spec documents for this operation, 0 = unknown
}

// Output is the invented response.
type Output struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

const system = `You are the backend of a mock HTTP API used for local development.
Given one HTTP request, answer with the response a real, well-designed API would return.
Rules:
- Reply with ONE JSON object and nothing else: {"status": <int>, "headers": {..}, "body": <any JSON>}.
- If a response schema is given, the body MUST follow it exactly (field names, types, required fields).
- If the request looks like a well-known public API (Google, GitHub, Stripe, Slack...), copy its real response shape.
- Invent realistic, internally consistent data (ids from the URL, plausible names, ISO dates). No lorem ipsum.
- This mock serves local development: assume every request is valid and answer with SUCCESS.
  Return 4xx only when the request is plainly impossible (e.g. unparseable JSON body), never for missing optional or "required" fields.
- If a status is given, use exactly that status.
- Writes (POST/PUT/PATCH) echo the sent fields back with server fields added (id, createdAt). DELETE → 204 with body null.`

// Exchange is one earlier request and its answer, for prompt stubs.
type Exchange struct {
	Time              string // RFC 3339, UTC
	Method, URI, Body string
	Status            int
	Response          string
}

// PromptInput is a prompt stub's request: the author's description of the
// endpoint, what came before, and the request to answer now.
type PromptInput struct {
	Prompt  string
	Now     string     // RFC 3339, UTC: the time of the current request
	History []Exchange // oldest first
	Input
}

const promptSystem = `You are one endpoint of a mock HTTP API used in tests. The test author described how it behaves.
Answer the CURRENT request the way that description says, given the earlier requests and answers (they are the state: what was created, approved, deleted...).
Rules:
- Reply with ONE JSON object and nothing else: {"status": <int>, "headers": {..}, "body": <any JSON>}.
- Follow the description exactly, including statuses and field names it gives. Keep ids and values consistent with earlier answers.
- When the description does not cover something, answer as a real, well-designed API would.`

// RespondPrompt answers a prompt stub.
func (c *Client) RespondPrompt(ctx context.Context, in PromptInput) (*Output, error) {
	var user strings.Builder
	fmt.Fprintf(&user, "Endpoint description:\n%s\n", in.Prompt)
	if in.Hint != "" {
		fmt.Fprintf(&user, "\nAbout this API: %s\n", in.Hint)
	}
	if len(in.History) == 0 {
		user.WriteString("\nEarlier requests: none.\n")
	} else {
		user.WriteString("\nEarlier requests, oldest first:\n")
		for i, h := range in.History {
			fmt.Fprintf(&user, "%d. [%s] %s %s", i+1, h.Time, h.Method, h.URI)
			if h.Body != "" {
				fmt.Fprintf(&user, " body=%s", h.Body)
			}
			fmt.Fprintf(&user, " → %d %s\n", h.Status, h.Response)
		}
	}
	fmt.Fprintf(&user, "\nCURRENT request (at %s):\n%s %s\n", in.Now, in.Method, in.URI)
	for k, v := range in.Headers {
		fmt.Fprintf(&user, "%s: %s\n", k, v)
	}
	if in.Body != "" {
		fmt.Fprintf(&user, "\n%s\n", in.Body)
	}
	text, err := c.completeWith(ctx, promptSystem, user.String())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.Provider, err)
	}
	return parse(text)
}

func (c *Client) Respond(ctx context.Context, in Input) (*Output, error) {
	var user strings.Builder
	fmt.Fprintf(&user, "%s %s\n", in.Method, in.URI)
	for k, v := range in.Headers {
		fmt.Fprintf(&user, "%s: %s\n", k, v)
	}
	if in.Body != "" {
		fmt.Fprintf(&user, "\n%s\n", in.Body)
	}
	if in.Schema != "" {
		fmt.Fprintf(&user, "\nResponse JSON schema:\n%s\n", in.Schema)
	}
	if in.Status != 0 {
		fmt.Fprintf(&user, "\nStatus: %d\n", in.Status)
	}
	if in.Hint != "" {
		fmt.Fprintf(&user, "\nAbout this API: %s\n", in.Hint)
	}

	text, err := c.complete(ctx, user.String())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.Provider, err)
	}
	return parse(text)
}

// complete sends one system+user turn and returns the reply text.
func (c *Client) complete(ctx context.Context, user string) (string, error) {
	return c.completeWith(ctx, system, user)
}

func (c *Client) completeWith(ctx context.Context, system, user string) (string, error) {
	var req map[string]any
	path := "/v1/messages"
	if c.Format == OpenAI {
		path = "/v1/chat/completions"
		req = map[string]any{"model": c.Model, "max_tokens": 4096, "messages": []map[string]string{
			{"role": "system", "content": system}, {"role": "user", "content": user}}}
	} else {
		req = map[string]any{"model": c.Model, "max_tokens": 4096, "system": system,
			"messages": []map[string]string{{"role": "user", "content": user}}}
	}
	raw, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+path, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", "application/json")
	if c.Format == OpenAI {
		if c.Key != "" { // local servers (Ollama, llama.cpp) take none
			hr.Header.Set("Authorization", "Bearer "+c.Key)
		}
	} else {
		hr.Header.Set("x-api-key", c.Key)
		hr.Header.Set("anthropic-version", "2023-06-01")
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, body)
	}
	var msg struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"` // Anthropic
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"` // OpenAI
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return "", err
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	for _, ch := range msg.Choices {
		text.WriteString(ch.Message.Content)
	}
	return text.String(), nil
}

// parse takes the first {...} object out of the reply (the model sometimes
// wraps it in a ```json fence).
func parse(s string) (*Output, error) {
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j < i {
		return nil, fmt.Errorf("llm: no JSON in reply: %.200s", s)
	}
	var out Output
	if err := json.Unmarshal([]byte(s[i:j+1]), &out); err != nil {
		return nil, fmt.Errorf("llm: bad JSON: %w: %.200s", err, s)
	}
	if out.Status == 0 {
		out.Status = http.StatusOK
	}
	return &out, nil
}

// Only for CERBER_URL: a gateway whose name resolves to a LAN address at
// home, where macOS blocks LAN connections from Go binaries without Local
// Network permission. On a refused dial it retries through public DNS
// (1.1.1.1). Other providers use the default transport.
var publicDNS = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "udp", "1.1.1.1:53")
}}

var (
	plainDial  = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	publicDial = (&net.Dialer{Timeout: 15 * time.Second, Resolver: publicDNS}).DialContext
)

var transport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := plainDial(ctx, network, addr)
		if err == nil || ctx.Err() != nil {
			return c, err
		}
		if pc, perr := publicDial(ctx, network, addr); perr == nil {
			return pc, nil
		}
		return nil, err
	},
	ForceAttemptHTTP2:   true,
	TLSHandshakeTimeout: 15 * time.Second,
}
