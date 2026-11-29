package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/abxengg/codist-model"
	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// fallbackModels are the Claude models that take server-side fallbacks: when a safety check declines a request (it
// can mistake review of security code for misuse), Anthropic answers it with another model in the same call instead
// of returning nothing.
var fallbackModels = map[string]bool{
	"claude-opus-5-5": true, "claude-opus-5": true, "claude-sonnet-5-5": true,
	"claude-fable-5-2": true, "claude-fable-5-1": true,
}

// client is the Anthropic SDK client for this model, made once. The SDK sends the key, the API version and the
// beta headers, and waits and tries again on 429, 529 and 5xx as Retry-After says.
func (m *Model) client() *anthropic.Client {
	if m.ant == nil {
		opts := []option.RequestOption{option.WithBaseURL(m.Service.URL), option.WithMaxRetries(m.Tries - 1)}
		if m.key.Set() {
			opts = append(opts, option.WithAPIKey(m.key.v))
		}
		c := anthropic.NewClient(opts...)
		m.ant = &c
	}
	return m.ant
}

// apiError says what went wrong in a call to Anthropic, in words a person can act on.
func (m *Model) apiError(err error) error {
	var e *anthropic.Error
	if errors.As(err, &e) {
		switch e.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("anthropic refused the key (%d); set CODIST_MODEL_KEY or ANTHROPIC_API_KEY, or log in with `ant auth login`", e.StatusCode)
		case http.StatusNotFound:
			return fmt.Errorf("anthropic has no model %s", m.Name)
		case http.StatusTooManyRequests, 529:
			if e.Response != nil { // a wait longer than a review can hold: paused until then, as for the other services
				if d, ok := asked(e.Response.Header, []byte(e.RawJSON())); ok && d > maxWait {
					m.pause(time.Now().Add(d), m.key.hide(limitWords("anthropic", []byte(e.RawJSON()))))
					if perr := m.paused(); perr != nil {
						return perr
					}
				}
			}
			return fmt.Errorf("anthropic is busy (%d), still after %d tries", e.StatusCode, m.Tries)
		}
		return fmt.Errorf("anthropic said %d: %s", e.StatusCode, strings.TrimSpace(e.RawJSON()))
	}
	return fmt.Errorf("anthropic: %w", err)
}

// statusAnthropic asks for the model by name: the answer says both that the key works and that the model exists.
func (m *Model) statusAnthropic(ctx context.Context) (bool, string) {
	if _, err := m.client().Models.Get(ctx, m.Name, anthropic.ModelGetParams{}); err != nil {
		return false, m.key.hide(m.apiError(err).Error())
	}
	return true, "ready"
}

// chatAnthropic is one call to Anthropic's Messages API. The reply follows the schema through structured outputs.
// No temperature is sent (current Claude models refuse it) and thinking is left to the model, with Effort saying how
// much; the token limit leaves room for the thinking as well as the reply.
//
// The reply is streamed: the SDK gives a call that is not streamed at most 10 minutes, and a model thinking hard about
// a large file can take longer. The system prompt, the same for every file Codist reviews, is marked for the cache:
// read back within 5 minutes it costs a twentieth of its price on claude-opus-5-5.
func (m *Model) chatAnthropic(ctx context.Context, system, user string, schema any) (call, error) {
	p := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(m.Name),
		MaxTokens: 16000,
		System:    []anthropic.BetaTextBlockParam{{Text: system, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}},
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(user))},
	}
	if m.Effort != "" && m.Effort != "none" {
		p.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(m.Effort)
	}
	if schema != nil {
		p.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: strict(schema)}
	}
	if fallbackModels[m.Name] {
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
	}
	stream := m.client().Beta.Messages.NewStreaming(ctx, p)
	defer stream.Close()
	msg := anthropic.BetaMessage{}
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return call{}, fmt.Errorf("anthropic reply unreadable: %w", err)
		}
	}
	// What the call used is counted even when it failed part way: those tokens are billed too.
	c := call{served: string(msg.Model), tokens: Tokens{In: msg.Usage.InputTokens, CacheWrite: msg.Usage.CacheCreationInputTokens,
		CacheRead: msg.Usage.CacheReadInputTokens, Out: msg.Usage.OutputTokens}}
	c.usage = model.Usage{PromptTokens: int(c.tokens.In + c.tokens.CacheWrite + c.tokens.CacheRead), ReplyTokens: int(c.tokens.Out)}
	if err := stream.Err(); err != nil {
		return c, m.apiError(err)
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return c, fmt.Errorf("anthropic declined to answer (%s)", orNone(string(msg.StopDetails.Category)))
	case anthropic.BetaStopReasonMaxTokens:
		return c, fmt.Errorf("anthropic cut the reply off at %d tokens", p.MaxTokens)
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	c.reply = text.String()
	return c, nil
}

func orNone(s string) string {
	if s == "" {
		return "no reason given"
	}
	return s
}
