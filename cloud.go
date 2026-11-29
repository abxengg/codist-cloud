package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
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

	key    *Key // a pointer, so printing a Model with %+v shows an address, not the key
	from   string
	http   *http.Client
	ant    *anthropic.Client
	price  Price
	priced bool
	spend  *Spend
	hold   *hold // the service asked for no calls for a while (pause.go)
}

// call is what one call to a service gave: the reply, its tokens as Codist counts them and as they are billed, and
// the model that answered, which a server-side fallback can change.
type call struct {
	reply  string
	usage  model.Usage
	tokens Tokens
	served string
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
	price, priced, err := priceFor(name)
	if err != nil {
		return nil, err
	}
	m := &Model{Service: s, Name: name, Effort: effort, Tries: 4, key: &k, from: from, hold: &hold{},
		http: &http.Client{Timeout: 10 * time.Minute}, price: price, priced: priced}
	logger().Info("cloud model", "service", s.Name, "model", name, "key_from", from)
	return m, nil
}

// Limit counts what this model's calls cost in s, and refuses calls with ErrDailyLimit once the day's spending reaches
// s.Limit. A model whose price is not known cannot keep a limit, so that is an error that says how to give the price.
func (m *Model) Limit(s *Spend) error {
	if s.Limit > 0 && !m.priced {
		return fmt.Errorf("the price of %s at %s is not known, so the daily limit of $%.2f cannot be kept: set CODIST_CLOUD_PRICE to \"in,out\" in dollars per million tokens, from the service's price page, or CODIST_CLOUD_DAILY_LIMIT=none",
			m.Name, m.Service.Name, s.Limit)
	}
	m.spend = s
	return nil
}

// cost is what tokens cost on this model, or on served when a server-side fallback answered and its price is known.
// ok is false when no price is known.
func (m *Model) cost(served string, t Tokens) (float64, bool) {
	if served != "" && served != m.Name && os.Getenv("CODIST_CLOUD_PRICE") == "" {
		if p, ok := Prices[served]; ok {
			return p.Cost(t), true
		}
	}
	return m.price.Cost(t), m.priced
}

// KeyFrom says where the key came from (CODIST_MODEL_KEY, OPENAI_API_KEY, the system keychain), or "" for none.
func (m *Model) KeyFrom() string { return m.from }

// Status says whether the service takes the key and has the model, in words a person can act on. Once the day's
// spending reaches the limit, or while the service has asked for no calls (its free tier's day is used up), it says
// that instead, so Codist waits rather than reading commits whose calls would be refused.
func (m *Model) Status(ctx context.Context) (bool, string) {
	if err := m.paused(); err != nil {
		return false, err.Error()
	}
	if m.spend != nil {
		if err := m.spend.check(); err != nil {
			return false, err.Error()
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if m.Service.Protocol == ProtocolAnthropic {
		return m.statusAnthropic(ctx)
	}
	return m.statusOpenAI(ctx)
}

// Chat sends a system and user message and returns the reply, which is JSON text: following schema when one is
// given. It waits and tries again when the service is busy, and sends nothing while the service has asked for no
// calls (ErrPaused).
func (m *Model) Chat(ctx context.Context, system, user string, schema any) (string, model.Usage, error) {
	if err := m.paused(); err != nil {
		return "", model.Usage{}, err
	}
	if m.spend != nil {
		if err := m.spend.check(); err != nil {
			return "", model.Usage{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	start := time.Now()
	var c call
	var err error
	if m.Service.Protocol == ProtocolAnthropic {
		c, err = m.chatAnthropic(ctx, system, user, schema)
	} else {
		c, err = m.chatOpenAI(ctx, system, user, schema)
	}
	c.usage.Took = time.Since(start)
	if c.served == "" {
		c.served = m.Name
	}
	dollars, priced := m.cost(c.served, c.tokens)
	if m.spend != nil && c.tokens != (Tokens{}) {
		if serr := m.spend.add(c.served, c.tokens, dollars); serr != nil {
			logger().Warn("cloud spending not saved", "dir", m.spend.Dir, "err", serr)
		}
	}
	if err != nil {
		if !errors.Is(err, ErrPaused) { // a pause's words were cleaned when it began
			err = fmt.Errorf("%s", m.key.hide(err.Error()))
		}
		logger().Warn("cloud call failed", "service", m.Service.Name, "model", m.Name, "took", c.usage.Took.Round(time.Millisecond), "err", err)
		return "", c.usage, err
	}
	attrs := []any{"service", m.Service.Name, "model", c.served, "prompt_tokens", c.usage.PromptTokens, "cached_tokens", c.tokens.CacheRead,
		"reply_tokens", c.usage.ReplyTokens, "took", c.usage.Took.Round(time.Millisecond)}
	if priced {
		attrs = append(attrs, "dollars", fmt.Sprintf("%.4f", dollars))
	}
	if c.served != m.Name {
		logger().Info("cloud call answered by another model", "asked", m.Name, "answered", c.served)
	}
	logger().Debug("cloud call", attrs...)
	return unfence(c.reply), c.usage, nil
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

// maxWait is the longest one wait may be. A service that asks for longer is out of its limit for the day: the model
// is paused until then (ErrPaused) rather than holding the review lane or failing every file in turn.
var maxWait = 2 * time.Minute

// wait is how long to wait before try n (1 for the second send): what the service asked for (asked), else 2, 4, 8
// seconds. ok is false when that is longer than maxWait.
func wait(h http.Header, raw []byte, n int) (time.Duration, bool) {
	d := time.Duration(1<<n) * time.Second
	if a, ok := asked(h, raw); ok {
		d = a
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
