package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultLimit is the daily spending limit, in dollars, when CODIST_CLOUD_DAILY_LIMIT does not set one. On
// claude-opus-5-5 a file of 8,000 prompt tokens with a reply of 4,000 (thinking included) costs about $0.11, so $5 is
// about 45 such files; how much a review really thinks is to be measured (#5).
const DefaultLimit = 5.0

// ErrDailyLimit is the error of a call made once the day's cloud spending has reached the limit. Codist then reviews
// with the local model until midnight, local time.
var ErrDailyLimit = errors.New("today's cloud spending reached its limit")

// Day is what cloud calls cost on one day, or in one month when summed.
type Day struct {
	Calls        int     `json:"calls"`
	PromptTokens int64   `json:"promptTokens"`
	ReplyTokens  int64   `json:"replyTokens"`
	Dollars      float64 `json:"dollars"`
	// Models counts calls by the model that answered: a server-side fallback can answer with another one.
	Models map[string]int `json:"models,omitempty"`
}

// Spend keeps what cloud calls cost, day by day, in one file for the person: every repository adds to it, so the
// limit is for the person, not for each repository. Once a day reaches Limit, calls are refused until midnight. A call
// that starts under the limit is finished, so a day can end one call over it.
type Spend struct {
	Path  string
	Limit float64 // dollars a day; 0 means no limit

	mu  sync.Mutex
	now func() time.Time
}

// DefaultSpendPath is the spending file in the person's configuration folder.
func DefaultSpendPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "codist", "cloud-spend.json")
}

// NewSpend keeps spending in path, with the limit from CODIST_CLOUD_DAILY_LIMIT: dollars a day, "none" for no limit,
// or DefaultLimit when unset.
func NewSpend(path string) (*Spend, error) {
	limit := DefaultLimit
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("CODIST_CLOUD_DAILY_LIMIT"))); v {
	case "":
	case "none":
		limit = 0
	default:
		f, err := strconv.ParseFloat(strings.TrimPrefix(v, "$"), 64)
		if err != nil || f <= 0 {
			return nil, fmt.Errorf("CODIST_CLOUD_DAILY_LIMIT is %q: give dollars a day, such as 5, or none", v)
		}
		limit = f
	}
	return &Spend{Path: path, Limit: limit}, nil
}

func (s *Spend) today() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// spendFile is the file's shape: one Day for each date, as 2006-01-02 in local time.
type spendFile struct {
	Days map[string]Day `json:"days"`
}

func (s *Spend) read() (spendFile, error) {
	f := spendFile{Days: map[string]Day{}}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err != nil {
		// Starting again from nothing would lift the limit, so a broken file stops cloud calls instead.
		return f, fmt.Errorf("cannot read the cloud spending in %s (%v): fix or delete that file", s.Path, err)
	}
	if f.Days == nil {
		f.Days = map[string]Day{}
	}
	return f, nil
}

// Day is what was spent on the day of t.
func (s *Spend) Day(t time.Time) (Day, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	return f.Days[t.Format(time.DateOnly)], err
}

// Month is what was spent in the month of t.
func (s *Spend) Month(t time.Time) (Day, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	var m Day
	prefix := t.Format("2006-01-")
	for date, d := range f.Days {
		if strings.HasPrefix(date, prefix) {
			m.Calls += d.Calls
			m.PromptTokens += d.PromptTokens
			m.ReplyTokens += d.ReplyTokens
			m.Dollars += d.Dollars
			for name, n := range d.Models {
				if m.Models == nil {
					m.Models = map[string]int{}
				}
				m.Models[name] += n
			}
		}
	}
	return m, err
}

// check says whether a call may start: no error while today is under the limit.
func (s *Spend) check() error {
	if s.Limit <= 0 {
		return nil
	}
	d, err := s.Day(s.today())
	if err != nil {
		return err
	}
	if d.Dollars >= s.Limit {
		return fmt.Errorf("%w: $%.2f of $%.2f (CODIST_CLOUD_DAILY_LIMIT); cloud calls start again at midnight", ErrDailyLimit, d.Dollars, s.Limit)
	}
	return nil
}

// add counts one call. Days more than 400 days old are dropped, so the file stays small.
func (s *Spend) add(served string, t Tokens, dollars float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return err
	}
	now := s.today()
	key := now.Format(time.DateOnly)
	d := f.Days[key]
	d.Calls++
	d.PromptTokens += t.In + t.CacheWrite + t.CacheRead
	d.ReplyTokens += t.Out
	d.Dollars += dollars
	if d.Models == nil {
		d.Models = map[string]int{}
	}
	d.Models[served]++
	f.Days[key] = d
	oldest := now.AddDate(0, 0, -400).Format(time.DateOnly)
	for date := range f.Days {
		if date < oldest {
			delete(f.Days, date)
		}
	}
	b, _ := json.MarshalIndent(f, "", " ")
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	// Written whole to a new file, then renamed over the old one, so a crash never leaves half a file.
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}
