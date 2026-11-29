package cloud

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPriceCost(t *testing.T) {
	opus := Prices["claude-opus-5-5"]
	// 900 new prompt tokens at $4, 100 read from the cache at $0.20, 250 reply tokens at $20, per million.
	if got := opus.Cost(Tokens{In: 900, CacheRead: 100, Out: 250}); !near(got, 0.00862) {
		t.Errorf("opus %v", got)
	}
	// Writing to the cache costs 1.25 times a new token.
	if got := opus.Cost(Tokens{CacheWrite: 1_000_000}); !near(got, 5) {
		t.Errorf("cache write %v", got)
	}
	// Claude Haiku 5.5 costs five times as much once the prompt is over 100,000 tokens.
	haiku := Prices["claude-haiku-5-5"]
	if a, b := haiku.Cost(Tokens{In: 100_000, Out: 1000}), haiku.Cost(Tokens{In: 100_001, Out: 1000}); !near(a, 0.0105) || !near(b, 0.0525005) {
		t.Errorf("haiku %v %v", a, b)
	}
	// Every model a server-side fallback can answer with has a price.
	for name := range fallbackModels {
		if _, ok := Prices[name]; !ok {
			t.Errorf("no price for %s", name)
		}
	}
}

func TestPriceFromEnvironment(t *testing.T) {
	isolate(t)
	t.Setenv("CODIST_CLOUD_PRICE", "2.5, $10")
	if p, ok, err := priceFor("gpt-test"); err != nil || !ok || p != (Price{In: 2.5, Out: 10, CacheRead: 2.5}) {
		t.Errorf("%+v %v %v", p, ok, err)
	}
	t.Setenv("CODIST_CLOUD_PRICE", "1,4,0.1")
	if p, _, _ := priceFor("claude-opus-5-5"); p != (Price{In: 1, Out: 4, CacheRead: 0.1}) {
		t.Errorf("the variable wins over the table: %+v", p)
	}
	for _, bad := range []string{"5", "a,b", "1,-2", "1,2,3,4"} {
		t.Setenv("CODIST_CLOUD_PRICE", bad)
		if _, ok, err := priceFor("x"); ok || err == nil || !strings.Contains(err.Error(), "CODIST_CLOUD_PRICE") {
			t.Errorf("%q: %v %v", bad, ok, err)
		}
	}
	t.Setenv("CODIST_CLOUD_PRICE", "")
	if _, ok, err := priceFor("gpt-test"); ok || err != nil {
		t.Errorf("unknown model: %v %v", ok, err)
	}
}

func TestNewSpendLimit(t *testing.T) {
	isolate(t)
	for v, want := range map[string]float64{"": DefaultLimit, "none": 0, "7.5": 7.5, "$2": 2} {
		t.Setenv("CODIST_CLOUD_DAILY_LIMIT", v)
		if s, err := NewSpend("x"); err != nil || s.Limit != want {
			t.Errorf("%q: %v %v", v, s, err)
		}
	}
	for _, bad := range []string{"abc", "0", "-1"} {
		t.Setenv("CODIST_CLOUD_DAILY_LIMIT", bad)
		if _, err := NewSpend("x"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// limited is a Claude model at a fake service whose calls each cost $0.00862, counted in a new spending file.
func limited(t *testing.T, limit float64, to string) (*Model, *Spend, *atomic.Int32) {
	var n atomic.Int32
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		writeStream(w, to, "end_turn", "{}")
	})
	s := &Spend{Dir: filepath.Join(t.TempDir(), "codist", "cloud-spend"), Limit: limit}
	if err := m.Limit(s); err != nil {
		t.Fatal(err)
	}
	return m, s, &n
}

func TestDailyLimitStopsCalls(t *testing.T) {
	m, s, n := limited(t, 0.01, "")
	day := time.Date(2026, 11, 29, 23, 0, 0, 0, time.Local)
	s.now = func() time.Time { return day }
	ctx := context.Background()
	// The first call leaves the day under $0.01, so the second starts; it ends the day over the limit.
	for i := range 2 {
		if _, _, err := m.Chat(ctx, "s", "u", nil); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	_, _, err := m.Chat(ctx, "s", "u", nil)
	if !errors.Is(err, ErrDailyLimit) || !strings.Contains(err.Error(), "$0.02 of $0.01") || n.Load() != 2 {
		t.Fatalf("third call: %v, service called %d times", err, n.Load())
	}
	// Status says so, so Codist waits instead of reading commits whose calls would be refused.
	if ok, note := m.Status(ctx); ok || !strings.Contains(note, "reached its limit") || n.Load() != 2 {
		t.Errorf("status over the limit: %v %q", ok, note)
	}
	d, _ := s.Day(day)
	if d.Calls != 2 || d.PromptTokens != 2000 || d.ReplyTokens != 500 || !near(d.Dollars, 0.01724) || d.Models["claude-opus-5-5"] != 2 {
		t.Errorf("day %+v", d)
	}
	// The next day starts again from nothing, and the month counts both days.
	s.now = func() time.Time { return day.Add(2 * time.Hour) }
	if _, _, err := m.Chat(ctx, "s", "u", nil); err != nil {
		t.Fatalf("next day: %v", err)
	}
	if mo, _ := s.Month(day); mo.Calls != 3 || !near(mo.Dollars, 3*0.00862) {
		t.Errorf("month %+v", mo)
	}
	// Another process reading the same file sees the same spending.
	other := &Spend{Dir: s.Dir}
	if d, err := other.Day(day); err != nil || d.Calls != 2 {
		t.Errorf("read again: %+v %v", d, err)
	}
}

func TestFallbackPricedByTheModelThatAnswered(t *testing.T) {
	m, s, _ := limited(t, 1, "claude-sonnet-5-5")
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	d, _ := s.Day(time.Now())
	// At Sonnet's price: 900 × $2 + 100 × $0.10 + 250 × $10, per million.
	if d.Models["claude-sonnet-5-5"] != 1 || !near(d.Dollars, 0.00431) {
		t.Errorf("day %+v", d)
	}
}

func TestFailedCallsAreCounted(t *testing.T) {
	m := fake(t, "claude-opus-5-5", ProtocolAnthropic, func(w http.ResponseWriter, r *http.Request) {
		streamReply(w, "refusal", "")
	})
	s := &Spend{Dir: t.TempDir(), Limit: 1}
	m.Limit(s)
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err == nil {
		t.Fatal("refusal not an error")
	}
	if d, _ := s.Day(time.Now()); d.Calls != 1 || d.Dollars <= 0 {
		t.Errorf("a declined call is billed too: %+v", d)
	}
}

func TestLimitNeedsAPrice(t *testing.T) {
	var n atomic.Int32
	m := fake(t, "gpt-test", ProtocolOpenAI, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":100}}`)
	})
	s := &Spend{Dir: t.TempDir(), Limit: 5}
	if err := m.Limit(s); err == nil || !strings.Contains(err.Error(), "CODIST_CLOUD_PRICE") || !strings.Contains(err.Error(), "CODIST_CLOUD_DAILY_LIMIT=none") {
		t.Fatalf("unknown price: %v", err)
	}
	// With no limit, calls are counted without a price.
	if err := m.Limit(&Spend{Dir: s.Dir}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Chat(context.Background(), "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Day(time.Now()); d.Calls != 1 || d.PromptTokens != 1000 || d.Dollars != 0 {
		t.Errorf("unpriced %+v", d)
	}
	// With a price given, the limit can be kept.
	t.Setenv("CODIST_CLOUD_PRICE", "2.5,10")
	m2, err := New(m.Service, "gpt-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := m2.Limit(s); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m2.Chat(context.Background(), "s", "u", nil); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Day(time.Now()); d.Calls != 2 || !near(d.Dollars, 0.0035) {
		t.Errorf("priced %+v", d)
	}
}

func TestUnreadableSpendingStopsCalls(t *testing.T) {
	m, s, n := limited(t, 5, "")
	// The folder is a file, so the month's spending cannot be read.
	os.MkdirAll(filepath.Dir(s.Dir), 0o700)
	os.WriteFile(s.Dir, []byte("x"), 0o600)
	_, _, err := m.Chat(context.Background(), "s", "u", nil)
	if err == nil || !strings.Contains(err.Error(), "fix or delete it") || n.Load() != 0 {
		t.Fatalf("%v, service called %d times", err, n.Load())
	}
}

func TestBrokenLineLosesOneCall(t *testing.T) {
	s := &Spend{Dir: t.TempDir()}
	day := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	s.now = func() time.Time { return day }
	if err := s.add("claude-opus-5-5", Tokens{In: 10, Out: 5}, 0.5); err != nil {
		t.Fatal(err)
	}
	// A write cut short by a crash, then a line that is not JSON at all.
	f, _ := os.OpenFile(s.monthFile(day), os.O_WRONLY|os.O_APPEND, 0)
	f.WriteString(`{"at":"2026-11-29T12:00:00Z","model":"claude-opus-5-5","in":10,"out":5,"doll` + "\nnot json\n\n")
	f.Close()
	if err := s.add("claude-sonnet-5-5", Tokens{In: 10, CacheRead: 3, Out: 5}, 0.25); err != nil {
		t.Fatal(err)
	}
	d, err := s.Day(day)
	if err != nil || d.Calls != 2 || !near(d.Dollars, 0.75) || d.PromptTokens != 23 || d.Models["claude-sonnet-5-5"] != 1 {
		t.Errorf("%+v %v", d, err)
	}
	// Another day of the same month is in the month, not in the day.
	s.now = func() time.Time { return day.AddDate(0, 0, -1) }
	s.add("claude-opus-5-5", Tokens{In: 1}, 1)
	if d, _ := s.Day(day); d.Calls != 2 {
		t.Errorf("day %+v", d)
	}
	if mo, _ := s.Month(day); mo.Calls != 3 || !near(mo.Dollars, 1.75) {
		t.Errorf("month %+v", mo)
	}
}

func TestOldMonthsDropped(t *testing.T) {
	s := &Spend{Dir: t.TempDir()}
	for _, name := range []string{"2025-09.jsonl", "2025-10.jsonl", "2026-10.jsonl", "notes.txt"} {
		os.WriteFile(filepath.Join(s.Dir, name), []byte("\n"), 0o600)
	}
	s.now = func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local) }
	s.add("m", Tokens{In: 1}, 0) // the first call of 2026-11
	var names []string
	entries, _ := os.ReadDir(s.Dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, " "); got != "2025-10.jsonl 2026-10.jsonl 2026-11.jsonl notes.txt" {
		t.Errorf("left %s", got)
	}
}

// TestSpendingFromManyProcesses is several Codist processes and repositories spending at once: every call is counted.
func TestSpendingFromManyProcesses(t *testing.T) {
	const each = 50
	if dir := os.Getenv("CODIST_TEST_SPEND_DIR"); dir != "" {
		s := &Spend{Dir: dir}
		for range each {
			if err := s.add("child", Tokens{In: 1, Out: 1}, 0.01); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	dir := t.TempDir()
	var cmds []*exec.Cmd
	for range 4 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSpendingFromManyProcesses$", "-test.count=1")
		cmd.Env = append(os.Environ(), "CODIST_TEST_SPEND_DIR="+dir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	// Meanwhile two repositories in this process, each with its own Spend on the same folder.
	var wg sync.WaitGroup
	for _, s := range []*Spend{{Dir: dir}, {Dir: dir}} {
		for range each {
			wg.Go(func() {
				if err := s.add("parent", Tokens{In: 1, Out: 1}, 0.01); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	d, err := (&Spend{Dir: dir}).Day(time.Now())
	if err != nil || d.Calls != 6*each || d.Models["child"] != 4*each || d.Models["parent"] != 2*each || !near(d.Dollars, 6*each*0.01) {
		t.Errorf("%d of %d calls counted: %+v %v", d.Calls, 6*each, d, err)
	}
}
