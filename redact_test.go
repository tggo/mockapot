package mockapot_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tggo/mockapot"
)

const secret = "ghp_s3cr3t+/="

func call(t *testing.T, base string) (string, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/login?token="+url.QueryEscape(secret), strings.NewReader(`{"key":"`+secret+`","user":"a"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.Header.Get("X-Echo")
}

func TestRedact(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo", r.URL.Query().Get("token"))
		w.Header().Set("Set-Cookie", "s="+secret)
		io.WriteString(w, `{"token":"`+r.URL.Query().Get("token")+`","note":"old"}`)
	}))
	defer up.Close()
	dir := filepath.Join(t.TempDir(), "testdata")
	opts := []mockapot.Option{
		mockapot.Record(up.URL),
		mockapot.Redact("<TOKEN>", secret),
		mockapot.BeforeSave(func(r *mockapot.Recording) { r.Body = strings.Replace(r.Body, "old", "hooked", 1) }),
	}
	t.Run("record", func(t *testing.T) {
		t.Setenv(mockapot.RecordEnv, "1")
		m := mockapot.Start(t, dir, opts...)
		if body, echo := call(t, m.URL); !strings.Contains(body, secret) || echo != secret {
			t.Fatalf("recording must pass the real answer: %s %s", body, echo)
		}
	})
	files, _ := filepath.Glob(filepath.Join(dir, "mappings", "*.json"))
	if len(files) != 1 {
		t.Fatalf("stubs: %v", files)
	}
	if strings.Contains(files[0], "s3cr3t") {
		t.Fatalf("secret in the file name: %s", files[0])
	}
	saved, _ := os.ReadFile(files[0])
	for _, leak := range []string{"s3cr3t", "Set-Cookie", "Bearer"} {
		if strings.Contains(string(saved), leak) {
			t.Fatalf("%s in the stub:\n%s", leak, saved)
		}
	}
	if !strings.Contains(string(saved), "<TOKEN>") || !strings.Contains(string(saved), "hooked") {
		t.Fatalf("stub:\n%s", saved)
	}
	t.Run("replay", func(t *testing.T) {
		up.Close()
		m := mockapot.Start(t, dir, opts...)
		body, echo := call(t, m.URL)
		if !strings.Contains(body, `"token":"`+secret+`"`) || !strings.Contains(body, "hooked") || echo != secret {
			t.Fatalf("replay: %s %s", body, echo)
		}
	})
	t.Run("replay in CI", func(t *testing.T) { // no real token: code and Redact get the same fallback
		const fake = "fake-token"
		m := mockapot.Start(t, dir, mockapot.Redact("<TOKEN>", fake),
			mockapot.BeforeResponse(func(r *mockapot.Recording) { r.Header["X-Replayed"] = "1" }))
		req, _ := http.NewRequest("POST", m.URL+"/login?token="+fake, strings.NewReader(`{"key":"`+fake+`","user":"a"}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 || resp.Header.Get("X-Echo") != fake || resp.Header.Get("X-Replayed") != "1" {
			t.Fatalf("%v %v %v", resp.StatusCode, resp.Header, err)
		}
	})
	t.Run("BeforeLoad", func(t *testing.T) { // change stubs as they are read, testdata stays as it is
		m := mockapot.Start(t, dir, mockapot.Redact("<TOKEN>", secret),
			mockapot.BeforeLoad(func(r *mockapot.Recording) { r.Status = 503 }))
		req, _ := http.NewRequest("POST", m.URL+"/login?token="+url.QueryEscape(secret), strings.NewReader(`{"key":"`+secret+`","user":"a"}`))
		resp, _ := http.DefaultClient.Do(req)
		if resp.StatusCode != 503 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		saved, _ := os.ReadFile(files[0])
		if strings.Contains(string(saved), "503") {
			t.Fatal("BeforeLoad wrote into testdata")
		}
	})
}
