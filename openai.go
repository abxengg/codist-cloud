package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/abxengg/codist-model"
)

// noSchema remembers the services that refused a JSON schema in response_format, so later calls ask for plain JSON
// at once instead of being refused each time.
var noSchema sync.Map

// send makes one request to the service, with the key, and tries again while the service is busy. A service that asks
// for a longer wait than maxWait pauses the model until then, and send returns ErrPaused.
func (m *Model) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	for n := 1; ; n++ {
		req, err := http.NewRequestWithContext(ctx, method, m.Service.URL+path, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if m.key.Set() {
			req.Header.Set("Authorization", "Bearer "+m.key.v)
		}
		resp, err := m.http.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("%s: %w", m.Service.Name, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if !busy(resp.StatusCode) {
			return resp.StatusCode, raw, nil
		}
		d, ok := wait(resp.Header, raw, n)
		if !ok { // out of its limit for longer than a review can wait, as when a free tier's day is used up
			m.pause(time.Now().Add(d), m.key.hide(limitWords(m.Service.Name, raw)))
			if err := m.paused(); err != nil {
				return 0, nil, err
			}
		}
		if !ok || n >= m.Tries {
			return resp.StatusCode, raw, nil
		}
		logger().Info("cloud service busy; waiting", "service", m.Service.Name, "status", resp.StatusCode, "wait", d, "try", n+1)
		if err := sleep(ctx, d); err != nil {
			return 0, nil, err
		}
	}
}

// refused is the error for a reply that is not a 200, in the service's own words, with the key taken out.
func (m *Model) refused(code int, raw []byte) error {
	msg := strings.TrimSpace(string(raw))
	if e := serviceError(raw); e.Message != "" {
		msg = strings.TrimSpace(e.Message)
	} else if len(msg) > 300 {
		msg = msg[:300]
	}
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s refused the key (%d): %s", m.Service.Name, code, m.key.hide(msg))
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s says too many requests, still after %d tries: %s", m.Service.Name, m.Tries, m.key.hide(msg))
	}
	return fmt.Errorf("%s said %d: %s", m.Service.Name, code, m.key.hide(msg))
}

// statusOpenAI asks the service for its models: it answers only with a key it takes.
func (m *Model) statusOpenAI(ctx context.Context) (bool, string) {
	code, raw, err := m.send(ctx, http.MethodGet, "/models", nil)
	if errors.Is(err, ErrPaused) {
		return false, err.Error()
	}
	if err != nil {
		return false, "could not reach " + m.Service.Name + ": " + m.key.hide(err.Error())
	}
	if code != http.StatusOK {
		return false, m.refused(code, raw).Error()
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return false, m.Service.Name + " answered /models with something that is not a model list"
	}
	var names []string
	for _, d := range list.Data {
		id := strings.TrimPrefix(d.ID, "models/") // Gemini names its models models/…
		if id == m.Name || d.ID == m.Name {
			return true, "ready"
		}
		names = append(names, id)
	}
	if len(names) == 0 { // some gateways list nothing; the first call will say whether the model is there
		return true, "ready (the service lists no models, so " + m.Name + " is not checked)"
	}
	return false, fmt.Sprintf("%s has no model %s; it has, among others: %s", m.Service.Name, m.Name, strings.Join(names[:min(8, len(names))], ", "))
}

// chatOpenAI is one call to /chat/completions. No temperature or token limit is sent: several services' newer
// models refuse anything but their own, and the schema already bounds the reply.
func (m *Model) chatOpenAI(ctx context.Context, system, user string, schema any) (call, error) {
	req := map[string]any{
		"model":    m.Name,
		"messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
	}
	_, plain := noSchema.Load(m.Service.URL)
	if schema != nil && !plain {
		req["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "answer", "schema": schema}}
	} else {
		req["response_format"] = map[string]any{"type": "json_object"}
	}
	body, _ := json.Marshal(req)
	code, raw, err := m.send(ctx, http.MethodPost, "/chat/completions", body)
	if err != nil {
		return call{}, err
	}
	if code == http.StatusBadRequest && schema != nil && !plain && strings.Contains(strings.ToLower(string(raw)), "response_format") {
		// The service or this model does not take a JSON schema: ask for plain JSON. The prompt still names the fields.
		logger().Info("cloud service refused the JSON schema; asking for plain JSON", "service", m.Service.Name, "model", m.Name)
		noSchema.Store(m.Service.URL, true)
		return m.chatOpenAI(ctx, system, user, schema)
	}
	if code != http.StatusOK {
		return call{}, m.refused(code, raw)
	}
	var reply struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Total      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return call{}, fmt.Errorf("%s reply unreadable: %w", m.Service.Name, err)
	}
	// Every prompt token is priced as new: services report cached ones in different ways, and this can only overstate.
	// The reply is all the tokens the model wrote, thinking included, as Anthropic and OpenAI count it: Gemini leaves its
	// thinking out of completion_tokens and counts it only in total_tokens, but bills it as output (on 2026-11-29 a
	// short question was 5 completion tokens of a total 524 written).
	out := max(reply.Usage.Completion, reply.Usage.Total-reply.Usage.Prompt)
	c := call{served: m.Name, tokens: Tokens{In: int64(reply.Usage.Prompt), Out: int64(out)},
		usage: model.Usage{PromptTokens: reply.Usage.Prompt, ReplyTokens: out}}
	if len(reply.Choices) == 0 {
		return c, fmt.Errorf("%s sent no reply", m.Service.Name)
	}
	first := reply.Choices[0]
	switch {
	case first.Message.Refusal != "":
		return c, fmt.Errorf("%s declined to answer: %s", m.Service.Name, first.Message.Refusal)
	case first.FinishReason == "length":
		return c, fmt.Errorf("%s cut the reply off at its length limit", m.Service.Name)
	}
	c.reply = first.Message.Content
	return c, nil
}
