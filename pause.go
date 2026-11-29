package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrPaused is the error of a call made while the service has said it takes no more calls for a while, as when a free
// tier's requests for the day are used up. No call is sent meanwhile, and Model.Status says so too, so Codist waits
// until then and reads on.
var ErrPaused = errors.New("the cloud service takes no more calls for now")

// hold is how long the service asked for no calls, behind a pointer so a Model can still be printed by value.
type hold struct {
	mu    sync.Mutex
	until time.Time
	why   string
}

// pause remembers that the service asked for no calls before t; why is what it said, short.
func (m *Model) pause(t time.Time, why string) {
	if m.hold == nil {
		return
	}
	m.hold.mu.Lock()
	defer m.hold.mu.Unlock()
	if t.After(m.hold.until) {
		m.hold.until, m.hold.why = t, why
	}
	logger().Warn("cloud service paused calls", "service", m.Service.Name, "model", m.Name, "until", t.Format(time.DateTime), "why", why)
}

// paused is ErrPaused, in the service's words and with when calls start again, while a pause lasts; else nil.
func (m *Model) paused() error {
	if m.hold == nil {
		return nil
	}
	m.hold.mu.Lock()
	defer m.hold.mu.Unlock()
	now := time.Now()
	if !now.Before(m.hold.until) {
		return nil
	}
	return fmt.Errorf("%w: %s; calls start again at %s", ErrPaused, m.hold.why, clock(m.hold.until, now))
}

// clock is t as a person reads it: the time, with the day when it is not today.
func clock(t, now time.Time) string {
	if y, mo, d := t.Date(); y == now.Year() && mo == now.Month() && d == now.Day() {
		return t.Format("15:04")
	}
	return t.Format("15:04 on 2 Jan")
}

// asked is how long the service asked for before the next call: Retry-After (seconds, or a date), else Google's
// RetryInfo in the error body ("retryDelay": "50112s"), which Gemini sends with no header. ok is false when it asked
// nothing.
func asked(h http.Header, raw []byte) (time.Duration, bool) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil {
			return time.Duration(s * float64(time.Second)), true
		}
		if t, err := http.ParseTime(v); err == nil {
			return time.Until(t), true
		}
	}
	for _, d := range serviceError(raw).details() {
		if v, err := time.ParseDuration(d.RetryDelay); err == nil && d.RetryDelay != "" {
			return v, true
		}
	}
	return 0, false
}

// errorBody is the error in a service's reply: {"error": {...}} from most, [{"error": {...}}] from Gemini.
type errorBody struct {
	Message string `json:"message"`
	// Details are Google's: RetryInfo says how long to wait, QuotaFailure which limit was reached. Kept raw, so a
	// service that sends something else under this name still has its message read.
	Details json.RawMessage `json:"details"`
}

type errorDetail struct {
	RetryDelay string `json:"retryDelay"`
	Violations []struct {
		Description string            `json:"description"`
		QuotaValue  string            `json:"quotaValue"`
		Dimensions  map[string]string `json:"quotaDimensions"`
	} `json:"violations"`
}

func (e errorBody) details() []errorDetail {
	var d []errorDetail
	json.Unmarshal(e.Details, &d)
	return d
}

func serviceError(raw []byte) errorBody {
	var one struct {
		Error errorBody `json:"error"`
	}
	if json.Unmarshal(raw, &one) == nil && one.Error.Message != "" {
		return one.Error
	}
	var many []struct {
		Error errorBody `json:"error"`
	}
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many[0].Error
	}
	return errorBody{}
}

// limitWords is what the service said about the limit it reached, short: Google's description of the quota with its
// size, such as "Generate content requests per day limit exceeded on Free Tier (20 for gemini-3-flash)", else the
// first line of its message.
func limitWords(service string, raw []byte) string {
	e := serviceError(raw)
	for _, d := range e.details() {
		for _, v := range d.Violations {
			s := strings.TrimSuffix(strings.TrimSpace(strings.SplitN(v.Description, " See ", 2)[0]), ".")
			if s == "" {
				continue
			}
			if v.QuotaValue != "" {
				s += " (" + v.QuotaValue
				if name := v.Dimensions["model"]; name != "" {
					s += " for " + name
				}
				s += ")"
			}
			return service + ": " + s
		}
	}
	msg, _, _ := strings.Cut(strings.TrimSpace(e.Message), "\n")
	if msg = strings.TrimSpace(msg); msg == "" {
		msg = "too many requests"
	}
	return service + ": " + msg
}
