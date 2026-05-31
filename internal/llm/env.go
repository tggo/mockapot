package llm

import (
	"fmt"
	"net/http"
	"time"
)

// Where the key comes from, first match wins:
//
//	LLM_BASE_URL + LLM_API_KEY [+ LLM_MODEL]   any OpenAI-compatible /v1/chat/completions
//	                                            (OpenAI, OpenRouter, vLLM, llama.cpp, Ollama)
//	CERBER_URL + CERBER_API_KEY                 an Anthropic /v1/messages gateway
//	ANTHROPIC_API_KEY [+ ANTHROPIC_BASE_URL]    Anthropic directly
const EnvHelp = "LLM_BASE_URL + LLM_API_KEY (OpenAI-compatible), CERBER_URL + CERBER_API_KEY, or ANTHROPIC_API_KEY"

// DefaultModel is used for Anthropic endpoints when -model is not given.
const DefaultModel = "claude-haiku-5-5"

// FromEnv builds a client from the environment. model "" means the
// provider's default (LLM_MODEL for OpenAI-compatible, DefaultModel
// otherwise). It returns nil and no error when nothing is configured.
func FromEnv(getenv func(string) string, model string) (*Client, error) {
	if u, k := getenv("LLM_BASE_URL"), getenv("LLM_API_KEY"); u != "" || k != "" {
		if u == "" {
			return nil, fmt.Errorf("LLM_API_KEY is set but LLM_BASE_URL is not")
		}
		if model == "" {
			model = getenv("LLM_MODEL")
		}
		if model == "" {
			return nil, fmt.Errorf("LLM_BASE_URL needs a model: LLM_MODEL or -model")
		}
		c := New(u, k, model)
		c.Format, c.Provider = OpenAI, "openai-compatible"
		c.HTTP = &http.Client{Timeout: 90 * time.Second}
		return c, nil
	}
	if model == "" {
		model = DefaultModel
	}
	if u, k := getenv("CERBER_URL"), getenv("CERBER_API_KEY"); u != "" && k != "" {
		c := New(u, k, model) // keeps the LAN/public-DNS dial fallback (see llm.go)
		c.Provider = "cerber"
		return c, nil
	}
	if k := getenv("ANTHROPIC_API_KEY"); k != "" {
		u := getenv("ANTHROPIC_BASE_URL")
		if u == "" {
			u = "https://api.anthropic.com"
		}
		c := New(u, k, model)
		c.Provider = "anthropic"
		c.HTTP = &http.Client{Timeout: 90 * time.Second}
		return c, nil
	}
	return nil, nil
}
