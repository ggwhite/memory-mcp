package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// endpoint 網路 provider 的共同設定。
type endpoint struct {
	BaseURL    string
	APIKey     string
	CheapModel string
	SynthModel string
	// Redact 非 nil 時，送出前套用在 System 與 Prompt。
	Redact func(string) string
	// HTTPClient 為 nil 時用 http.DefaultClient（逾時由 ctx 控制）。
	HTTPClient *http.Client
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatRequest 兩種 API 共用的請求格式；System 只有 Anthropic 用。
type chatRequest struct {
	Model     string    `json:"model"`
	MaxTokens int       `json:"max_tokens"`
	System    string    `json:"system,omitempty"`
	Messages  []message `json:"messages"`
}

// Anthropic 以 net/http 呼叫 Anthropic Messages API（{BaseURL}/v1/messages）。
type Anthropic endpoint

// Complete 見 Client；非 2xx 回傳含 status 的錯誤，stop_reason 為 refusal 時回傳錯誤。
func (a *Anthropic) Complete(ctx context.Context, req Request) (string, error) {
	req = applyRedact(a.Redact, req)
	body := chatRequest{System: req.System, Messages: []message{{Role: "user", Content: req.Prompt}}}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	headers := map[string]string{"x-api-key": a.APIKey, "anthropic-version": "2023-06-01"}
	if err := (*endpoint)(a).post(ctx, req, "/v1/messages", headers, body, &out); err != nil {
		return "", fmt.Errorf("anthropic: %w", err)
	}
	if out.StopReason == "refusal" {
		return "", errors.New("anthropic: model refused the request")
	}
	var b strings.Builder
	for _, c := range out.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("anthropic: empty response (stop_reason %q)", out.StopReason)
	}
	return b.String(), nil
}

// Name 見 Client。
func (a *Anthropic) Name() string { return "anthropic/" + a.CheapModel }

// Model 見 Modeler。
func (a *Anthropic) Model(t Tier) string { return pickModel(t, a.CheapModel, a.SynthModel) }

// OpenAI 呼叫 OpenAI 相容的 Chat Completions API（{BaseURL}/chat/completions），
// 也適用 Ollama（BaseURL http://localhost:11434/v1，APIKey 可留空）。
type OpenAI endpoint

// Complete 見 Client；非 2xx 回傳含 status 的錯誤，refusal 或 content_filter 時回傳錯誤。
func (o *OpenAI) Complete(ctx context.Context, req Request) (string, error) {
	req = applyRedact(o.Redact, req)
	var body chatRequest
	if req.System != "" {
		body.Messages = append(body.Messages, message{Role: "system", Content: req.System})
	}
	body.Messages = append(body.Messages, message{Role: "user", Content: req.Prompt})
	headers := map[string]string{}
	if o.APIKey != "" {
		headers["Authorization"] = "Bearer " + o.APIKey
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := (*endpoint)(o).post(ctx, req, "/chat/completions", headers, body, &out); err != nil {
		return "", fmt.Errorf("openai: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("openai: empty response (no choices)")
	}
	ch := out.Choices[0]
	if ch.Message.Refusal != "" || ch.FinishReason == "content_filter" {
		return "", errors.New("openai: model refused the request")
	}
	if ch.Message.Content == "" {
		return "", fmt.Errorf("openai: empty response (finish_reason %q)", ch.FinishReason)
	}
	return ch.Message.Content, nil
}

// Name 見 Client。
func (o *OpenAI) Name() string { return "openai/" + o.CheapModel }

// Model 見 Modeler。
func (o *OpenAI) Model(t Tier) string { return pickModel(t, o.CheapModel, o.SynthModel) }

// post 補上模型與 token 上限後以 tier 預設逾時 POST body，並把 2xx 回應解到 out；
// 非 2xx 回傳含 status 與部分 body 的錯誤。
func (e *endpoint) post(ctx context.Context, r Request, path string,
	headers map[string]string, body chatRequest, out any) error {
	ctx, cancel := withTierTimeout(ctx, r.Tier)
	defer cancel()
	body.Model, body.MaxTokens = pickModel(r.Tier, e.CheapModel, e.SynthModel), maxTokens(r)
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimSuffix(e.BaseURL, "/")+path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	hc := e.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("call: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// SetRedact 設定網路 provider（anthropic、openai）送出前套用在 System 與 Prompt 的遮蔽函式；
// 其他 Client（例如 claude-cli）不受影響。
func SetRedact(c Client, redact func(string) string) {
	switch p := c.(type) {
	case *Anthropic:
		p.Redact = redact
	case *OpenAI:
		p.Redact = redact
	}
}

func applyRedact(redact func(string) string, req Request) Request {
	if redact != nil {
		req.System, req.Prompt = redact(req.System), redact(req.Prompt)
	}
	return req
}
