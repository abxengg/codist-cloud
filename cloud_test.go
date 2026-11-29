package cloud

import (
	"bytes"
	"context"
	"encoding/json"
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
	if d, ok := wait(h, 1); d != 2*time.Second || !ok {
		t.Errorf("no header: %s", d)
	}
	h.Set("Retry-After", "7")
	if d, ok := wait(h, 1); d != 7*time.Second || !ok {
		t.Errorf("seconds: %s", d)
	}
	h.Set("Retry-After", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
	if _, ok := wait(h, 1); ok {
		t.Error("an hour's wait was taken")
	}
}

func TestUnfence(t *testing.T) {
	for in, want := range map[string]string{"{}": "{}", "```json\n{}\n```": "{}", "```\n{\"a\":1}```": `{"a":1}`, "  {} ": "{}"} {
		if got := unfence(in); got != want {
			t.Errorf("unfence(%q) = %q", in, got)
		}
	}
}
