package qassist

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/rishi-sangare/sleuth/internal/telemetry"
)

// Chat calls an OpenAI-compatible /v1/chat/completions endpoint.
type Chat struct {
	BaseURL string // e.g. http://localhost:6073
	Model   string // name reported in answers and telemetry
	// Remote is the model id sent to the server, when it differs from Model
	// (mlx_lm.server loads whatever id it is asked for).
	Remote string
	System string
	Shots  []Shot
	// Grammar is sent as llama-server's "grammar" field (GBNF). Leave empty
	// for servers that don't support it (mlx_lm.server).
	Grammar   string
	Logprobs  bool
	MaxTokens int
	// Provider is gen_ai.provider.name in telemetry (llama.cpp, mlx, ...).
	Provider string
	HTTP     *http.Client
}

func (c *Chat) Name() string { return c.Model }

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatReq struct {
	Model       string    `json:"model"`
	Messages    []chatMsg `json:"messages"`
	Temperature float64   `json:"temperature"`
	MaxTokens   int       `json:"max_tokens"`
	Grammar     string    `json:"grammar,omitempty"`
	Logprobs    bool      `json:"logprobs,omitempty"`
	Stop        []string  `json:"stop,omitempty"`
}

type chatResp struct {
	Choices []struct {
		Message  chatMsg `json:"message"`
		Logprobs *struct {
			Content []struct {
				Token   string  `json:"token"`
				Logprob float64 `json:"logprob"`
			} `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Messages builds the prompt: system, the few-shot pairs, then the request.
func (c *Chat) Messages(text string) []chatMsg {
	msgs := []chatMsg{{"system", c.System}}
	for _, s := range c.Shots {
		msgs = append(msgs, chatMsg{"user", s.Request}, chatMsg{"assistant", s.Query})
	}
	return append(msgs, chatMsg{"user", text})
}

func (c *Chat) Translate(ctx context.Context, text string) (a Answer, err error) {
	provider := c.Provider
	if provider == "" {
		provider = "openai_compatible"
	}
	ctx, end := telemetry.ModelCall(ctx, "chat", provider, c.Model)
	defer func() { end(a.Model, a.InTokens, a.OutTokens, err) }()
	return c.translate(ctx, text)
}

func (c *Chat) translate(ctx context.Context, text string) (Answer, error) {
	start := time.Now()
	maxTok := c.MaxTokens
	if maxTok == 0 {
		maxTok = 96
	}
	remote := c.Remote
	if remote == "" {
		remote = c.Model
	}
	body, _ := json.Marshal(chatReq{
		Model: remote, Messages: c.Messages(text), Temperature: 0, MaxTokens: maxTok,
		Grammar: c.Grammar, Logprobs: c.Logprobs, Stop: []string{"\n"},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	res, err := hc.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out chatResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return Answer{}, fmt.Errorf("%s: status %d: %.200s", c.Model, res.StatusCode, raw)
	}
	if out.Error != nil || res.StatusCode != 200 || len(out.Choices) == 0 {
		msg := fmt.Sprintf("status %d", res.StatusCode)
		if out.Error != nil {
			msg = out.Error.Message
		}
		return Answer{}, fmt.Errorf("%s: %s", c.Model, msg)
	}
	ch := out.Choices[0]
	a := Answer{
		Query: firstLine(ch.Message.Content), Model: c.Model,
		InTokens: out.Usage.PromptTokens, OutTokens: out.Usage.CompletionTokens, Ms: since(start),
	}
	if ch.Logprobs != nil && len(ch.Logprobs.Content) > 0 {
		lps := make([]float64, len(ch.Logprobs.Content))
		for i, t := range ch.Logprobs.Content {
			lps[i] = t.Logprob
		}
		a.MinLogprob, a.MeanLogprob = logprobStats(lps)
		a.HasLogprobs = true
	}
	if a.Query == "" {
		return a, ErrEmpty
	}
	return a, nil
}
