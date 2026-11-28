package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/abxengg/codist-model"
	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Model is one model at one cloud service, called with the person's own key. It answers Status and Chat, the two
// questions Codist asks a model, so it can stand in for a model server the person runs.
type Model struct {
	Service Service
	Name    string
	// Effort is how hard a Claude model thinks: low, medium, high, xhigh or max. CODIST_CLOUD_EFFORT changes it.
	// Code review gains from thinking, so it is high unless set.
	Effort string
	// Tries is how many times a call is sent when the service is busy (429) or failing (5xx).
	Tries int

	key  *Key // a pointer, so printing a Model with %+v shows an address, not the key
	from string
	http *http.Client
	ant  *anthropic.Client
}

// New makes a model at a service, with the key FindKey finds. A known service with no key is an error that says how
// to give one; Anthropic's alone may go without, since its SDK also reads a login made with Anthropic's `ant` tool.
func New(s Service, name string) (*Model, error) {
	if name == "" {
		name = s.Model
	}
	if name == "" {
		return nil, fmt.Errorf("name a model for %s, as model.name in .codist/config.lua", s.Name)
	}
	k, from := FindKey(s)
	if !k.Set() && s.Name != "custom" && s.Protocol != ProtocolAnthropic {
		msg := fmt.Sprintf("no API key for %s: set CODIST_MODEL_KEY or %s", s.Name, s.KeyEnv)
		if h := StoreHint(s.Name); h != "" {
			msg += ", or keep it in the system keychain: " + h
		}
		return nil, fmt.Errorf("%s", msg)
	}
	effort := strings.ToLower(strings.TrimSpace(os.Getenv("CODIST_CLOUD_EFFORT")))
	if effort == "" {
		effort = "high"
	}
	m := &Model{Service: s, Name: name, Effort: effort, Tries: 4, key: &k, from: from,
		http: &http.Client{Timeout: 10 * time.Minute}}
	logger().Info("cloud model", "service", s.Name, "model", name, "key_from", from)
	return m, nil
}

// KeyFrom says where the key came from (CODIST_MODEL_KEY, OPENAI_API_KEY, the system keychain), or "" for none.
func (m *Model) KeyFrom() string { return m.from }

// Status says whether the service takes the key and has the model, in words a person can act on.
func (m *Model) Status(ctx context.Context) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if m.Service.Protocol == ProtocolAnthropic {
		return m.statusAnthropic(ctx)
	}
	return m.statusOpenAI(ctx)
}

// Chat sends a system and user message and returns the reply, which is JSON text: following schema when one is
// given. It waits and tries again when the service is busy.
func (m *Model) Chat(ctx context.Context, system, user string, schema any) (string, model.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	start := time.Now()
	var reply string
	var u model.Usage
	var err error
	if m.Service.Protocol == ProtocolAnthropic {
		reply, u, err = m.chatAnthropic(ctx, system, user, schema)
	} else {
		reply, u, err = m.chatOpenAI(ctx, system, user, schema)
	}
	u.Took = time.Since(start)
	if err != nil {
		err = fmt.Errorf("%s", m.key.hide(err.Error()))
		logger().Warn("cloud call failed", "service", m.Service.Name, "model", m.Name, "took", u.Took.Round(time.Millisecond), "err", err)
		return "", u, err
	}
	logger().Debug("cloud call", "service", m.Service.Name, "model", m.Name, "prompt_tokens", u.PromptTokens,
		"reply_tokens", u.ReplyTokens, "took", u.Took.Round(time.Millisecond))
	return unfence(reply), u, nil
}

// unfence takes the reply out of a code fence, which some models add even when asked for JSON.
func unfence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "```json"), "```")
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "```"))
}

// busy says whether a status means "try again later": too many requests, or the service failing for a moment.
func busy(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusInternalServerError || code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout || code == 529 // Anthropic: overloaded
}

// maxWait is the longest one wait may be. A service that asks for longer is out of its limit for the day or the
// minute, and the call fails with its words rather than holding the review lane.
var maxWait = 2 * time.Minute

// wait is how long to wait before try n (1 for the second send): what the service asked for in Retry-After
// (seconds, or a date), else 2, 4, 8 seconds.
func wait(h http.Header, n int) (time.Duration, bool) {
	d := time.Duration(1<<n) * time.Second
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil {
			d = time.Duration(s * float64(time.Second))
		} else if t, err := http.ParseTime(v); err == nil {
			d = time.Until(t)
		}
	}
	if d < 0 {
		d = 0
	}
	return d, d <= maxWait
}

// sleep waits d, or less when ctx ends first.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// strict is schema as structured outputs takes it: every object closed to fields it does not name, and limits the
// format cannot enforce (lengths, counts, ranges) moved into the field's description, so the model still reads them.
func strict(schema any) map[string]any {
	raw, _ := json.Marshal(schema)
	var s any
	if json.Unmarshal(raw, &s) != nil {
		return nil
	}
	walk(s)
	m, _ := s.(map[string]any)
	return m
}

func walk(v any) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			walk(e)
		}
	case map[string]any:
		if x["type"] == "object" {
			x["additionalProperties"] = false
		}
		var notes []string
		for _, l := range []struct{ key, words string }{
			{"maxLength", "At most %v characters."}, {"minLength", "At least %v characters."},
			{"maxItems", "At most %v items."}, {"minimum", "At least %v."}, {"maximum", "At most %v."},
		} {
			if n, ok := x[l.key]; ok {
				notes = append(notes, fmt.Sprintf(l.words, n))
				delete(x, l.key)
			}
		}
		if n, ok := x["minItems"].(float64); ok && n > 1 {
			notes = append(notes, fmt.Sprintf("At least %v items.", n))
			delete(x, "minItems")
		}
		if len(notes) > 0 {
			d, _ := x["description"].(string)
			x["description"] = strings.TrimSpace(d + " " + strings.Join(notes, " "))
		}
		for k, e := range x {
			if k != "enum" && k != "required" {
				walk(e)
			}
		}
	}
}
