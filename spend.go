package cloud

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultLimit is the daily spending limit, in dollars, when CODIST_CLOUD_DAILY_LIMIT does not set one. On
// claude-opus-5-5 a file of 8,000 prompt tokens with a reply of 4,000 (thinking included) costs about $0.11, so $5 is
// about 45 such files; how much a review really thinks is to be measured (#5).
const DefaultLimit = 5.0

// ErrDailyLimit is the error of a call made once the day's cloud spending has reached the limit. Model.Status says
// so too, so Codist waits until midnight, local time, and then reads on.
var ErrDailyLimit = errors.New("today's cloud spending reached its limit")

// Day is what cloud calls cost on one day, or in one month.
type Day struct {
	Calls        int     `json:"calls"`
	PromptTokens int64   `json:"promptTokens"`
	ReplyTokens  int64   `json:"replyTokens"`
	Dollars      float64 `json:"dollars"`
	// Models counts calls by the model that answered: a server-side fallback can answer with another one.
	Models map[string]int `json:"models,omitempty"`
}

// Spend keeps what cloud calls cost in one folder for the person: every repository and every Codist process adds to
// it, so the limit is for the person, not for each repository. Once a day reaches Limit, calls are refused until
// midnight. A call that starts under the limit is finished, so a day can end over it by the calls that were running.
//
// The folder holds one file a month (2026-11.jsonl), one line a call. A call is added with a single append, never by
// reading the file and writing it back, so calls from several processes at once are all counted: appends do not
// overwrite each other on a local disk, on macOS, Linux and Windows alike.
type Spend struct {
	Dir   string
	Limit float64 // dollars a day; 0 means no limit

	now func() time.Time
}

// DefaultSpendDir is the spending folder in the person's configuration folder.
func DefaultSpendDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "codist", "cloud-spend")
}

// NewSpend keeps spending in dir, with the limit from CODIST_CLOUD_DAILY_LIMIT: dollars a day, "none" for no limit,
// or DefaultLimit when unset.
func NewSpend(dir string) (*Spend, error) {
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
	return &Spend{Dir: dir, Limit: limit}, nil
}

func (s *Spend) today() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// record is one call, one line of a month's file. At keeps the time zone it was written in, and its date in that zone
// is the call's day.
type record struct {
	At         time.Time `json:"at"`
	Model      string    `json:"model"`
	In         int64     `json:"in"`
	CacheWrite int64     `json:"cacheWrite,omitempty"`
	CacheRead  int64     `json:"cacheRead,omitempty"`
	Out        int64     `json:"out"`
	Dollars    float64   `json:"dollars"`
}

func (s *Spend) monthFile(t time.Time) string {
	return filepath.Join(s.Dir, t.Format("2006-01")+".jsonl")
}

// sum adds up the calls of t's month, or only of t's day when day is set. A line that cannot be read (a write cut
// short by a crash) is left out: it loses one call, where refusing the whole file would stop every cloud call.
func (s *Spend) sum(t time.Time, day bool) (Day, error) {
	var d Day
	path := s.monthFile(t)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		// Counting from nothing would lift the limit, so spending that cannot be read stops cloud calls instead.
		return d, fmt.Errorf("cannot read the cloud spending in %s (%v): fix or delete it", path, err)
	}
	defer f.Close()
	date := t.Format(time.DateOnly)
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var c record
		if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &c) == nil && (!day || c.At.Format(time.DateOnly) == date) {
			d.Calls++
			d.PromptTokens += c.In + c.CacheWrite + c.CacheRead
			d.ReplyTokens += c.Out
			d.Dollars += c.Dollars
			if d.Models == nil {
				d.Models = map[string]int{}
			}
			d.Models[c.Model]++
		}
		if err == io.EOF {
			return d, nil
		}
		if err != nil {
			return d, fmt.Errorf("cannot read the cloud spending in %s (%v): fix or delete it", path, err)
		}
	}
}

// Day is what was spent on the day of t.
func (s *Spend) Day(t time.Time) (Day, error) { return s.sum(t, true) }

// Month is what was spent in the month of t.
func (s *Spend) Month(t time.Time) (Day, error) { return s.sum(t, false) }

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

// add counts one call with a single append to the month's file.
func (s *Spend) add(served string, t Tokens, dollars float64) error {
	now := s.today()
	line, err := json.Marshal(record{At: now, Model: served, In: t.In, CacheWrite: t.CacheWrite, CacheRead: t.CacheRead, Out: t.Out, Dollars: dollars})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.monthFile(now), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	info, statErr := f.Stat()
	// One write, so another process's line cannot land inside this one.
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && statErr == nil && info.Size() == 0 {
		s.prune(now) // the first call of a month
	}
	return err
}

var monthName = regexp.MustCompile(`^\d{4}-\d{2}\.jsonl$`)

// prune drops the files of months more than 13 months before now, so the folder stays small.
func (s *Spend) prune(now time.Time) {
	oldest := time.Date(now.Year(), now.Month()-13, 1, 0, 0, 0, 0, now.Location()).Format("2006-01") + ".jsonl"
	entries, _ := os.ReadDir(s.Dir)
	for _, e := range entries {
		if name := e.Name(); monthName.MatchString(name) && name < oldest {
			os.Remove(filepath.Join(s.Dir, name))
		}
	}
}
