package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fake serves one canned reply and keeps the request it got.
type fake struct {
	srv    *httptest.Server
	path   string
	header http.Header
	body   map[string]any
}

func newFake(t *testing.T, status int, reply string) *fake {
	t.Helper()
	f := &fake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.path, f.header = r.URL.Path, r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &f.body)
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

const anthropicReply = `{"content":[{"type":"text","text":"{\"status\":201,\"headers\":{\"X-A\":\"b\"},\"body\":{\"id\":7}}"}]}`

func TestRespondAnthropicWire(t *testing.T) {
	f := newFake(t, 200, anthropicReply)
	c := New(f.srv.URL+"/v1/", "secret", "m1")
	out, err := c.Respond(context.Background(), Input{
		Method: "POST", URI: "/things", Headers: map[string]string{"Content-Type": "application/json"},
		Body: `{"n":1}`, Schema: `{"type":"object"}`, Hint: "Things API", Status: 201,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != 201 || out.Headers["X-A"] != "b" || string(out.Body) != `{"id":7}` {
		t.Errorf("out = %+v body %s", out, out.Body)
	}
	if f.path != "/v1/messages" {
		t.Errorf("path = %s (a trailing /v1/ on the base URL must not double)", f.path)
	}
	if f.header.Get("x-api-key") != "secret" || f.header.Get("anthropic-version") == "" || f.header.Get("Authorization") != "" {
		t.Errorf("headers = %v", f.header)
	}
	if f.body["model"] != "m1" || f.body["system"] == nil {
		t.Errorf("request body = %v", f.body)
	}
	user := f.body["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, want := range []string{"POST /things", "Content-Type: application/json", `{"n":1}`, `{"type":"object"}`, "Status: 201", "About this API: Things API"} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q:\n%s", want, user)
		}
	}
}

func TestRespondOpenAIWire(t *testing.T) {
	f := newFake(t, 200, "{\"choices\":[{\"message\":{\"content\":\"```json\\n{\\\"body\\\":[1]}\\n```\"}}]}")
	c := New(f.srv.URL, "", "local")
	c.Format = OpenAI
	out, err := c.Respond(context.Background(), Input{Method: "GET", URI: "/x"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != 200 || string(out.Body) != "[1]" {
		t.Errorf("out = %+v (status defaults to 200, fence is stripped)", out)
	}
	if f.path != "/v1/chat/completions" {
		t.Errorf("path = %s", f.path)
	}
	if f.header.Get("Authorization") != "" || f.header.Get("x-api-key") != "" {
		t.Errorf("a keyless local server got credentials headers: %v", f.header)
	}
	msgs := f.body["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Errorf("messages = %v", msgs)
	}

	c.Key = "k"
	if _, err := c.Respond(context.Background(), Input{Method: "GET", URI: "/x"}); err != nil {
		t.Fatal(err)
	}
	if got := f.header.Get("Authorization"); got != "Bearer k" {
		t.Errorf("Authorization = %q", got)
	}
}

func TestRespondErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		reply  string
		want   string
	}{
		{"http error", 529, "overloaded", "anthropic: HTTP 529: overloaded"},
		{"not json envelope", 200, "<html>", "invalid character"},
		{"no object in text", 200, `{"content":[{"type":"text","text":"sorry, no"}]}`, "no JSON in reply"},
		{"broken object", 200, `{"content":[{"type":"text","text":"{status: 1}"}]}`, "bad JSON"},
		{"only non-text blocks", 200, `{"content":[{"type":"tool_use"}]}`, "no JSON in reply"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t, c.status, c.reply)
			_, err := New(f.srv.URL, "k", "m").Respond(context.Background(), Input{Method: "GET", URI: "/"})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			// transport and envelope errors name the provider; reply-parsing ones say "llm:"
			if p := err.Error(); !strings.HasPrefix(p, "anthropic: ") && !strings.HasPrefix(p, "llm: ") {
				t.Errorf("err = %v, want a provider or llm prefix", err)
			}
		})
	}
}

func TestRespondConnectionError(t *testing.T) {
	f := newFake(t, 200, "")
	url := f.srv.URL
	f.srv.Close()
	if _, err := New(url, "k", "m").Respond(context.Background(), Input{Method: "GET", URI: "/"}); err == nil {
		t.Fatal("want an error from a closed server")
	}
}

func TestRespondPromptSendsHistoryAndState(t *testing.T) {
	f := newFake(t, 200, anthropicReply)
	c := New(f.srv.URL, "k", "m")
	c.Provider = "cerber"
	_, err := c.RespondPrompt(context.Background(), PromptInput{
		Prompt: "A todo list. POST creates, GET lists.",
		Now:    "2026-12-07T10:00:00Z",
		History: []Exchange{
			{Time: "2026-12-07T09:00:00Z", Method: "POST", URI: "/todos", Body: `{"t":"a"}`, Status: 201, Response: `{"id":1}`},
			{Time: "2026-12-07T09:30:00Z", Method: "GET", URI: "/todos", Status: 200, Response: `[{"id":1}]`},
		},
		Input: Input{Method: "GET", URI: "/todos/1", Headers: map[string]string{"Accept": "application/json"}, Body: "b", Hint: "Todos"},
	})
	if err != nil {
		t.Fatal(err)
	}
	user := f.body["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, want := range []string{
		"A todo list. POST creates, GET lists.", "About this API: Todos",
		`1. [2026-12-07T09:00:00Z] POST /todos body={"t":"a"} → 201 {"id":1}`,
		`2. [2026-12-07T09:30:00Z] GET /todos → 200 [{"id":1}]`,
		"CURRENT request (at 2026-12-07T10:00:00Z):\nGET /todos/1", "Accept: application/json",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("prompt lacks %q:\n%s", want, user)
		}
	}
	if !strings.Contains(f.body["system"].(string), "one endpoint of a mock HTTP API") {
		t.Error("prompt stubs must use the prompt system message")
	}

	// no history: says so
	if _, err := c.RespondPrompt(context.Background(), PromptInput{Prompt: "p", Input: Input{Method: "GET", URI: "/"}}); err != nil {
		t.Fatal(err)
	}
	user = f.body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(user, "Earlier requests: none.") {
		t.Errorf("prompt = %s", user)
	}
}

func TestRespondPromptErrorNamesProvider(t *testing.T) {
	f := newFake(t, 500, "boom")
	c := New(f.srv.URL, "k", "m")
	c.Provider = "cerber"
	_, err := c.RespondPrompt(context.Background(), PromptInput{Prompt: "p", Input: Input{Method: "GET", URI: "/"}})
	if err == nil || !strings.HasPrefix(err.Error(), "cerber: HTTP 500") {
		t.Fatalf("err = %v", err)
	}
}

func TestParse(t *testing.T) {
	out, err := parse(`here you go: {"status":404,"body":null} thanks`)
	if err != nil || out.Status != 404 {
		t.Fatalf("%+v %v", out, err)
	}
	if _, err := parse("no braces"); err == nil {
		t.Error("want an error without braces")
	}
	if _, err := parse("} {"); err == nil {
		t.Error("want an error when the closing brace comes first")
	}
}
