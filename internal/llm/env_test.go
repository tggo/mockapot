package llm

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnvPicksProviderInOrder(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		model     string
		provider  string
		format    Format
		wantModel string
		wantURL   string
	}{
		{"openai wins over the rest", map[string]string{"LLM_BASE_URL": "http://h:1/v1", "LLM_API_KEY": "k", "LLM_MODEL": "gpt", "ANTHROPIC_API_KEY": "a"}, "", "openai-compatible", OpenAI, "gpt", "http://h:1"},
		{"openai -model overrides LLM_MODEL", map[string]string{"LLM_BASE_URL": "http://h", "LLM_MODEL": "gpt"}, "other", "openai-compatible", OpenAI, "other", "http://h"},
		{"cerber", map[string]string{"CERBER_URL": "http://c/", "CERBER_API_KEY": "k"}, "", "cerber", Anthropic, DefaultModel, "http://c"},
		{"anthropic default url", map[string]string{"ANTHROPIC_API_KEY": "a"}, "m", "anthropic", Anthropic, "m", "https://api.anthropic.com"},
		{"anthropic base url", map[string]string{"ANTHROPIC_API_KEY": "a", "ANTHROPIC_BASE_URL": "http://proxy"}, "", "anthropic", Anthropic, DefaultModel, "http://proxy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := FromEnv(env(c.env), c.model)
			if err != nil || got == nil {
				t.Fatalf("got %v, %v", got, err)
			}
			if got.Provider != c.provider || got.Format != c.format || got.Model != c.wantModel || got.URL != c.wantURL {
				t.Errorf("got provider=%s format=%d model=%s url=%s", got.Provider, got.Format, got.Model, got.URL)
			}
		})
	}
}

func TestFromEnvNothingOrIncomplete(t *testing.T) {
	if c, err := FromEnv(env(nil), ""); c != nil || err != nil {
		t.Errorf("empty env: %v, %v (want nil, nil so the caller can explain)", c, err)
	}
	// a cerber URL without its key is not enough
	if c, _ := FromEnv(env(map[string]string{"CERBER_URL": "http://c"}), ""); c != nil {
		t.Error("CERBER_URL alone must not configure a client")
	}
	for name, e := range map[string]map[string]string{
		"LLM_API_KEY is set but LLM_BASE_URL is not": {"LLM_API_KEY": "k"},
		"needs a model": {"LLM_BASE_URL": "http://h"},
	} {
		if _, err := FromEnv(env(e), ""); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("env %v: err = %v, want %q", e, err, name)
		}
	}
}
