package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const secret = "sk-test-0123456789abcdef"

// schema is shaped like Codist's review schema: limits structured outputs cannot enforce, and an enum.
var schema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"findings": map[string]any{"type": "array", "maxItems": 5, "items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":    map[string]any{"type": "string", "maxLength": 80},
				"severity": map[string]any{"type": "string", "enum": []string{"high", "low"}},
			},
			"required": []string{"title", "severity"},
		}},
	},
	"required": []string{"findings"},
}

// isolate keeps a test from reading the person's own keys or keychain.
func isolate(t *testing.T) {
	for _, s := range Services {
		t.Setenv(s.KeyEnv, "")
	}
	t.Setenv("CODIST_MODEL_KEY", "")
	t.Setenv("CODIST_CLOUD_EFFORT", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	t.Setenv("CODIST_CLOUD_PRICE", "")
	t.Setenv("CODIST_CLOUD_DAILY_LIMIT", "")
	old := keychain
	keychain = func(string) string { return "" }
	t.Cleanup(func() { keychain = old })
}

// logs captures what the package logs, at every level, for the test's length.
func logs(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

func fake(t *testing.T, name, protocol string, h http.HandlerFunc) *Model {
	isolate(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		h(w, r)
	}))
	t.Cleanup(s.Close)
	t.Setenv("CODIST_MODEL_KEY", secret)
	url := s.URL
	if protocol == ProtocolOpenAI {
		url += "/v1"
	}
	m, err := New(Service{Name: "test", URL: url, Protocol: protocol, KeyEnv: "TEST_KEY"}, name)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestKeyNeverPrints(t *testing.T) {
	isolate(t)
	t.Setenv("OPENAI_API_KEY", secret)
	s, _ := Find("openai")
	m, err := New(s, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	b := logs(t)
	slog.Info("x", "key", *m.key, "model", m)
	j, _ := json.Marshal(map[string]any{"key": *m.key})
	for _, out := range []string{
		fmt.Sprint(*m.key), fmt.Sprintf("%v %+v %#v %s", *m.key, *m.key, *m.key, *m.key),
		fmt.Sprintf("%v %+v %#v", m, m, *m), b.String(), string(j),
	} {
		if strings.Contains(out, secret) {
			t.Errorf("the key was printed: %s", out)
		}
	}
	if m.KeyFrom() != "OPENAI_API_KEY" {
		t.Errorf("key from %q", m.KeyFrom())
	}
}

func TestFindKeyOrder(t *testing.T) {
	isolate(t)
	s, _ := Find("groq")
	if k, from := FindKey(s); k.Set() || from != "" {
		t.Errorf("found %v in %q with nothing set", k, from)
	}
	keychain = func(service string) string {
		if service == "groq" {
			return "from-keychain-123\n"
		}
		return ""
	}
	if k, from := FindKey(s); k.v != "from-keychain-123" || from != "the system keychain" {
		t.Errorf("keychain: %q from %q", k.v, from)
	}
	t.Setenv("GROQ_API_KEY", "from-groq-var")
	if k, from := FindKey(s); k.v != "from-groq-var" || from != "GROQ_API_KEY" {
		t.Errorf("service variable: %q from %q", k.v, from)
	}
	t.Setenv("CODIST_MODEL_KEY", "from-codist-var")
	if k, from := FindKey(s); k.v != "from-codist-var" || from != "CODIST_MODEL_KEY" {
		t.Errorf("CODIST_MODEL_KEY first: %q from %q", k.v, from)
	}
}

func TestNewNeedsKeyAndModel(t *testing.T) {
	isolate(t)
	s, _ := Find("mistral")
	if _, err := New(s, "m"); err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Errorf("no key: %v", err)
	}
	if _, err := New(s, ""); err == nil || !strings.Contains(err.Error(), "name a model") {
		t.Errorf("no model: %v", err)
	}
	a, _ := Find("anthropic")
	m, err := New(a, "") // Anthropic's SDK may find a login of its own; the default model is used
	if err != nil || m.Name != "claude-opus-5-5" || m.Effort != "high" {
		t.Errorf("anthropic default: %+v %v", m, err)
	}
	if c, ok := Find("https://gateway.example.com/v1/"); !ok || c.URL != "https://gateway.example.com/v1" || c.Protocol != ProtocolOpenAI {
		t.Errorf("address: %+v", c)
	}
	if _, ok := Find("nobody"); ok {
		t.Error("found a service that does not exist")
	}
}

func TestOpenAIChat(t *testing.T) {
	var got map[string]any
	m := fake(t, "gpt-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Errorf("%s %s auth sent %v", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
		}
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"choices":[{"message":{"content":"`+"```json\\n{\\\"findings\\\":[]}\\n```"+`"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":1200,"completion_tokens":40}}`)
	})
	reply, u, err := m.Chat(context.Background(), "sys", "diff", schema)
	if err != nil || reply != `{"findings":[]}` || u.PromptTokens != 1200 || u.ReplyTokens != 40 || u.Took <= 0 {
		t.Fatalf("reply %q usage %+v err %v", reply, u, err)
	}
	rf, _ := got["response_format"].(map[string]any)
	if rf["type"] != "json_schema" || got["temperature"] != nil || got["model"] != "gpt-test" {
		t.Errorf("request: %v", got)
	}
}

func TestOpenAIWaitsWhenBusy(t *testing.T) {
	var n atomic.Int32
	m := fake(t, "gpt-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"slow down"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil || n.Load() != 2 {
		t.Fatalf("calls %d err %v", n.Load(), err)
	}

	// A service that asks for a wait longer than maxWait is out of its limit: the call fails with its words.
	n.Store(0)
	m2 := fake(t, "gpt-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"daily limit reached"}}`)
	})
	_, _, err := m2.Chat(context.Background(), "s", "u", nil)
	if err == nil || !strings.Contains(err.Error(), "daily limit reached") || n.Load() != 1 {
		t.Errorf("calls %d err %v", n.Load(), err)
	}
}

// geminiDayUsedUp is what Gemini answered on 2026-11-29 once a free key's 20 requests of the day were used.
const geminiDayUsedUp = `[{
  "error": {
    "code": 429,
    "message": "You exceeded your current quota, please check your plan and billing details. For more information on this error, head to: https://aistudio.google.com/docs/rate-limits. To monitor your current usage, head to: https://ai.dev/rate-limit. \n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 20, model: gemini-3-flash, description: Generate content requests per day limit exceeded on Free Tier. See https://aistudio.google.com/docs/rate-limits.\nPlease retry in 13h55m12.767876793s.",
    "status": "RESOURCE_EXHAUSTED",
    "details": [
      {"@type": "type.googleapis.com/google.rpc.Help", "links": [{"description": "Learn more about Gemini API quotas", "url": "https://aistudio.google.com/docs/rate-limits"}]},
      {"@type": "type.googleapis.com/google.rpc.QuotaFailure", "violations": [{"description": "Generate content requests per day limit exceeded on Free Tier. See https://aistudio.google.com/docs/rate-limits.", "quotaMetric": "generativelanguage.googleapis.com/generate_content_free_tier_requests", "quotaId": "GenerateRequestsPerDayPerProjectPerModel-FreeTier", "quotaDimensions": {"model": "gemini-3-flash", "location": "global"}, "quotaValue": "20"}]},
      {"@type": "type.googleapis.com/google.rpc.RetryInfo", "retryDelay": "50112s"}
    ]
  }
}]`

// Gemini says how long to wait in the body, with no Retry-After. Once the day is used up it asks for hours: the model
// is paused until then, so the call fails at once in Google's words and nothing more is sent, Status included. On
// 2026-11-29 the old code tried each of 98 files 4 times and failed them all, while Status still said ready.
func TestGeminiDayUsedUpPauses(t *testing.T) {
	var chats, lists atomic.Int32
	m := fake(t, "gemini-3-flash-preview", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			lists.Add(1)
			io.WriteString(w, `{"data":[{"id":"models/gemini-3-flash-preview"}]}`)
			return
		}
		chats.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, geminiDayUsedUp)
	})
	start := time.Now()
	_, _, err := m.Chat(context.Background(), "s", "u", nil)
	if !errors.Is(err, ErrPaused) || chats.Load() != 1 || time.Since(start) > time.Second {
		t.Fatalf("calls %d in %s, err %v", chats.Load(), time.Since(start), err)
	}
	for _, want := range []string{"test: Generate content requests per day limit exceeded on Free Tier (20 for gemini-3-flash)", "calls start again at "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	m.hold.mu.Lock()
	until := m.hold.until
	m.hold.mu.Unlock()
	if d := time.Until(until); d < 50100*time.Second || d > 50112*time.Second {
		t.Errorf("paused for %s, Gemini asked for 50112s", d)
	}
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); !errors.Is(err, ErrPaused) || chats.Load() != 1 {
		t.Errorf("second call: %d sent, err %v", chats.Load(), err)
	}
	if ok, s := m.Status(context.Background()); ok || !strings.Contains(s, "per day limit") || lists.Load() != 0 {
		t.Errorf("status %v %q, models asked %d times", ok, s, lists.Load())
	}
	// The time comes: Status asks the service again, and calls go out.
	m.hold.mu.Lock()
	m.hold.until = time.Now().Add(-time.Second)
	m.hold.mu.Unlock()
	if ok, s := m.Status(context.Background()); !ok || lists.Load() != 1 {
		t.Errorf("after the pause: %v %q", ok, s)
	}
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); !errors.Is(err, ErrPaused) || chats.Load() != 2 {
		t.Errorf("after the pause: %d sent, err %v", chats.Load(), err)
	}
}

// A per-minute limit asks for seconds in the body: Codist waits that long, not its own 2 seconds, and tries again.
func TestGeminiMinuteLimitWaitsAsAsked(t *testing.T) {
	var n atomic.Int32
	m := fake(t, "gemini-3-flash-preview", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `[{"error":{"code":429,"message":"Quota exceeded for metric: generate_content_free_tier_requests, limit: 5","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.3s"}]}}]`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	})
	start := time.Now()
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil || n.Load() != 2 {
		t.Fatalf("calls %d err %v", n.Load(), err)
	}
	if took := time.Since(start); took < 300*time.Millisecond || took >= 2*time.Second {
		t.Errorf("took %s; Gemini asked for 0.3s", took)
	}
}

// Gemini counts its thinking only in total_tokens and bills it as output: the reply is priced with it. A service whose
// total is prompt plus completion, as OpenAI's, is priced as before.
func TestGeminiThinkingPriced(t *testing.T) {
	usage := `{"completion_tokens":5,"prompt_tokens":48,"total_tokens":572}`
	m := fake(t, "gemini-3-flash-preview", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}],"usage":`+usage+`}`)
	})
	t.Setenv("CODIST_CLOUD_PRICE", "0.5,3")
	m.price, m.priced, _ = priceFor(m.Name)
	spend := &Spend{Dir: t.TempDir(), Limit: 5}
	if err := m.Limit(spend); err != nil {
		t.Fatal(err)
	}
	_, u, err := m.Chat(context.Background(), "s", "u", nil)
	if err != nil || u.PromptTokens != 48 || u.ReplyTokens != 524 {
		t.Fatalf("usage %+v err %v", u, err)
	}
	usage = `{"completion_tokens":40,"prompt_tokens":1200,"total_tokens":1240}`
	if _, u, err := m.Chat(context.Background(), "s", "u", nil); err != nil || u.ReplyTokens != 40 {
		t.Fatalf("usage %+v err %v", u, err)
	}
	d, _ := spend.Day(time.Now())
	want := (48*0.5 + 524*3 + 1200*0.5 + 40*3) / 1e6
	if d.Calls != 2 || d.ReplyTokens != 564 || d.Dollars < want-1e-12 || d.Dollars > want+1e-12 {
		t.Errorf("spent %+v, want $%.6f", d, want)
	}
}

// Gemini sends its errors in a list; their message is read, not cut at 300 characters.
func TestGeminiErrorListRead(t *testing.T) {
	m := fake(t, "gemini-3-flash-preview", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `[{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}]`)
	})
	_, _, err := m.Chat(context.Background(), "s", "u", nil)
	if err == nil || err.Error() != "test said 400: API key not valid. Please pass a valid API key." {
		t.Errorf("err %v", err)
	}
}

func TestOpenAIPlainJSONWhenSchemaRefused(t *testing.T) {
	var formats []string
	m := fake(t, "llama-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ResponseFormat struct {
				Type string `json:"type"`
			} `json:"response_format"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		formats = append(formats, req.ResponseFormat.Type)
		if req.ResponseFormat.Type == "json_schema" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"response_format json_schema is not supported for this model"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"findings\":[]}"}}]}`)
	})
	for range 2 {
		if _, _, err := m.Chat(context.Background(), "s", "u", schema); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(formats, ",") != "json_schema,json_object,json_object" {
		t.Errorf("formats sent: %v", formats)
	}
}

func TestKeyNotInErrorsOrLogs(t *testing.T) {
	m := fake(t, "gpt-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // a service that quotes the key it refused
		io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+`"}}`)
	})
	b := logs(t)
	_, _, err := m.Chat(context.Background(), "s", "u", nil)
	ok, status := m.Status(context.Background())
	if err == nil || ok || !strings.Contains(err.Error(), "refused the key") || !strings.Contains(status, "refused the key") {
		t.Fatalf("err %v status %v %q", err, ok, status)
	}
	for _, out := range []string{err.Error(), status, b.String()} {
		if strings.Contains(out, secret) {
			t.Errorf("the key got out: %s", out)
		}
	}
}

func TestOpenAIStatus(t *testing.T) {
	list := `{"data":[{"id":"models/gemini-test"},{"id":"other"}]}`
	m := fake(t, "gemini-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path %s", r.URL.Path)
		}
		io.WriteString(w, list)
	})
	if ok, s := m.Status(context.Background()); !ok {
		t.Errorf("Gemini-style name: %s", s)
	}
	m.Name = "missing"
	if ok, s := m.Status(context.Background()); ok || !strings.Contains(s, "gemini-test") {
		t.Errorf("missing model: %v %s", ok, s)
	}
}

// streamReply streams a Messages API reply as Anthropic does: a thinking block, the text in two pieces, the stop
// reason, and usage of 900 new prompt tokens, 100 read from the cache and 250 reply tokens.
func streamReply(w http.ResponseWriter, stop, text string) { writeStream(w, "", stop, text) }

// writeStream is streamReply with a server-side fallback to the model to, when to is set.
func writeStream(w http.ResponseWriter, to, stop, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(name, data string) { fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data) }
	event("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",`+
		`"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":900,"cache_creation_input_tokens":0,"cache_read_input_tokens":100,"output_tokens":1}}}`)
	i := 0
	block := func(start string, deltas ...string) {
		event("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, start))
		for _, d := range deltas {
			event("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":%s}`, i, d))
		}
		event("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		i++
	}
	block(`{"type":"thinking","thinking":"","signature":""}`, `{"type":"thinking_delta","thinking":"Reading the diff."}`, `{"type":"signature_delta","signature":"x"}`)
	if to != "" {
		block(`{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"` + to + `"},"trigger":{"type":"refusal","category":"cyber"}}`)
	}
	if text != "" {
		half := len(text) / 2
		a, _ := json.Marshal(text[:half])
		b, _ := json.Marshal(text[half:])
		block(`{"type":"text","text":""}`, `{"type":"text_delta","text":`+string(a)+`}`, `{"type":"text_delta","text":`+string(b)+`}`)
	}
	event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":{"output_tokens":250}}`)
	event("message_stop", `{"type":"message_stop"}`)
}

func TestAnthropicChat(t *testing.T) {
	var got map[string]any
	var hdr http.Header
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path %s", r.URL.Path)
		}
		hdr = r.Header.Clone()
		json.NewDecoder(r.Body).Decode(&got)
		streamReply(w, "end_turn", `{"findings":[]}`)
	})
	reply, u, err := m.Chat(context.Background(), "sys", "diff", schema)
	if err != nil || reply != `{"findings":[]}` || u.PromptTokens != 1000 || u.ReplyTokens != 250 {
		t.Fatalf("reply %q usage %+v err %v", reply, u, err)
	}
	// The SDK sends the key as a bearer token (since API version 2026-10-21), and the version and beta headers.
	if hdr.Get("Authorization") != "Bearer "+secret || hdr.Get("Anthropic-Version") == "" || !strings.Contains(hdr.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("headers: key %v version %q beta %q", hdr.Get("Authorization") == "Bearer "+secret, hdr.Get("Anthropic-Version"), hdr.Get("Anthropic-Beta"))
	}
	oc, _ := got["output_config"].(map[string]any)
	f, _ := oc["format"].(map[string]any)
	s, _ := f["schema"].(map[string]any)
	if oc["effort"] != "high" || f["type"] != "json_schema" || s["additionalProperties"] != false || got["fallbacks"] != "default" ||
		got["temperature"] != nil || got["thinking"] != nil || got["stream"] != true {
		t.Errorf("request: %v", got)
	}
	// The system prompt, the same for every file, is marked for the 5-minute cache.
	sys, _ := got["system"].([]any)
	if len(sys) != 1 || sys[0].(map[string]any)["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Errorf("system not cached: %v", got["system"])
	}
	items := s["properties"].(map[string]any)["findings"].(map[string]any)
	title := items["items"].(map[string]any)["properties"].(map[string]any)["title"].(map[string]any)
	if items["maxItems"] != nil || title["maxLength"] != nil || title["description"] != "At most 80 characters." {
		t.Errorf("limits not moved to descriptions: %v %v", items, title)
	}
}

func TestAnthropicOtherModelNoFallbacks(t *testing.T) {
	var got map[string]any
	m := fake(t, "claude-haiku-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		if strings.Contains(r.Header.Get("Anthropic-Beta"), "fallback") {
			t.Errorf("beta %q", r.Header.Get("Anthropic-Beta"))
		}
		streamReply(w, "end_turn", "{}")
	})
	t.Setenv("CODIST_CLOUD_EFFORT", "none")
	m.Effort = "none"
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	if got["fallbacks"] != nil || got["output_config"] != nil {
		t.Errorf("request: %v", got)
	}
}

func TestAnthropicWaitsWhenBusy(t *testing.T) {
	var n atomic.Int32
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After-Ms", "1")
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(529)
			io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
			return
		}
		streamReply(w, "end_turn", "{}")
	})
	start := time.Now()
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil || n.Load() != 2 {
		t.Fatalf("calls %d err %v", n.Load(), err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("waited %s", time.Since(start))
	}
}

// A rate limit that asks for an hour pauses a Claude model as it does the others.
func TestAnthropicLongWaitPauses(t *testing.T) {
	var n atomic.Int32
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your organization's rate limit."}}`)
	})
	m.Tries = 1
	_, _, err := m.Chat(context.Background(), "s", "u", nil)
	if !errors.Is(err, ErrPaused) || !strings.Contains(err.Error(), "anthropic: This request would exceed your organization's rate limit") {
		t.Fatalf("err %v", err)
	}
	sent := n.Load()
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); !errors.Is(err, ErrPaused) || n.Load() != sent {
		t.Errorf("second call: %d sent, err %v", n.Load()-sent, err)
	}
	if ok, _ := m.Status(context.Background()); ok || n.Load() != sent {
		t.Errorf("status %v, %d sent", ok, n.Load()-sent)
	}
}

func TestAnthropicRefusalAndCutOff(t *testing.T) {
	stop := "refusal"
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		streamReply(w, stop, "")
	})
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err == nil || !strings.Contains(err.Error(), "declined") {
		t.Errorf("refusal: %v", err)
	}
	stop = "max_tokens"
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err == nil || !strings.Contains(err.Error(), "cut the reply off") {
		t.Errorf("cut off: %v", err)
	}
}

func TestAnthropicStatus(t *testing.T) {
	code := http.StatusOK
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models/claude-opus-5-5" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(code)
		if code == http.StatusOK {
			io.WriteString(w, `{"type":"model","id":"claude-opus-5-5","display_name":"Claude Opus 5.5","created_at":"2026-01-01T00:00:00Z"}`)
			return
		}
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key `+secret+`"}}`)
	})
	if ok, s := m.Status(context.Background()); !ok {
		t.Errorf("ready: %s", s)
	}
	code = http.StatusUnauthorized
	if ok, s := m.Status(context.Background()); ok || !strings.Contains(s, "refused the key") || strings.Contains(s, secret) {
		t.Errorf("bad key: %v %s", ok, s)
	}
}

func TestWait(t *testing.T) {
	h := http.Header{}
	if d, ok := wait(h, nil, 1); d != 2*time.Second || !ok {
		t.Errorf("no header: %s", d)
	}
	h.Set("Retry-After", "7")
	if d, ok := wait(h, nil, 1); d != 7*time.Second || !ok {
		t.Errorf("seconds: %s", d)
	}
	h.Set("Retry-After", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	if _, ok := wait(h, nil, 1); ok {
		t.Error("an hour's wait was taken")
	}
	body := []byte(`[{"error":{"message":"m","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"37s"}]}}]`)
	if d, ok := wait(http.Header{}, body, 1); d != 37*time.Second || !ok {
		t.Errorf("Google's retryDelay: %s %v", d, ok)
	}
	if _, ok := wait(http.Header{}, []byte(geminiDayUsedUp), 1); ok {
		t.Error("a day's wait was taken")
	}
	if d, ok := wait(http.Header{}, []byte(`{"error":{"message":"bad","details":"some text"}}`), 2); d != 4*time.Second || !ok {
		t.Errorf("details that are not Google's: %s", d)
	}
	if e := serviceError([]byte(`{"error":{"message":"bad","details":"some text"}}`)); e.Message != "bad" {
		t.Errorf("message hidden by details: %+v", e)
	}
}

func TestClock(t *testing.T) {
	now := time.Date(2026, 11, 29, 23, 33, 0, 0, time.Local)
	if s := clock(now.Add(20*time.Minute), now); s != "23:53" {
		t.Errorf("today: %s", s)
	}
	if s := clock(now.Add(13*time.Hour+55*time.Minute), now); s != "13:28 on 30 Nov" {
		t.Errorf("tomorrow: %s", s)
	}
}

func TestUnfence(t *testing.T) {
	for in, want := range map[string]string{"{}": "{}", "```json\n{}\n```": "{}", "```\n{\"a\":1}```": `{"a":1}`, "  {} ": "{}"} {
		if got := unfence(in); got != want {
			t.Errorf("unfence(%q) = %q", in, got)
		}
	}
}
