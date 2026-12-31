package seatpace

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const ConfigEnv = "NEWAPI_SEAT_PACING_CONFIG_FILE"

type Tier struct {
	Streak      int   `json:"streak_minutes"`
	Requests    int   `json:"window_2h_requests"`
	Busy        int   `json:"window_2h_busy_minutes"`
	Fast        int   `json:"fast_streak_minutes,omitempty"`
	Hour        int   `json:"window_1h_requests,omitempty"`
	Extreme     int   `json:"extreme_streak_minutes,omitempty"`
	ExtremeHour int   `json:"extreme_window_1h_requests,omitempty"`
	Delay       []int `json:"delay_ms_range"`
	Gap         int   `json:"min_release_gap_ms"`
}
type Config struct {
	Mode        string   `json:"mode"`
	Groups      []string `json:"groups"`
	IdleSeconds int      `json:"idle_reset_seconds"`
	MaxMS       int      `json:"max_sleep_ms"`
	MaxWaiters  int      `json:"max_waiters_per_user"`
	Tier1       Tier     `json:"tier1"`
	Tier2       Tier     `json:"tier2"`
	Enforce     []int    `json:"enforce_user_ids"`
	Exempt      []int    `json:"exempt_user_ids"`
}

func Defaults() Config {
	return Config{Mode: "off", Groups: []string{"carpool-*", "cptm-*"}, IdleSeconds: 300, MaxMS: 6000, MaxWaiters: 10,
		Tier1: Tier{Streak: 150, Requests: 280, Busy: 85, Fast: 90, Hour: 380, Delay: []int{1000, 2000}, Gap: 1000},
		Tier2: Tier{Streak: 240, Requests: 320, Busy: 95, Extreme: 90, ExtremeHour: 500, Delay: []int{3000, 5000}, Gap: 2000}}
}

type policy struct {
	Config
	enforce, exempt map[int]bool
	changed         chan struct{}
}

func (p *policy) classify(d Decision) int {
	heavy, light := p.Tier2, p.Tier1
	if d.Streak >= heavy.Streak && (d.TwoHours >= heavy.Requests || d.BusyMinutes >= heavy.Busy) ||
		d.Streak >= heavy.Extreme && d.Hour >= heavy.ExtremeHour {
		return 2
	}
	if d.Streak >= light.Streak && (d.TwoHours >= light.Requests || d.BusyMinutes >= light.Busy) ||
		d.Streak >= light.Fast && d.Hour >= light.Hour {
		return 1
	}
	return 0
}
func (p *policy) enforces(id int) bool { return p.Mode == "enforce" || p.enforce[id] }
func (p *policy) matches(id int, group string) bool {
	if id <= 0 || p.exempt[id] {
		return false
	}
	for _, g := range p.Groups {
		if g == group || strings.HasSuffix(g, "*") && strings.HasPrefix(group, strings.TrimSuffix(g, "*")) {
			return true
		}
	}
	return false
}

var errInvalid = errors.New("invalid pacing configuration")

func compile(data []byte) (*policy, error) {
	c := Defaults()
	c.Mode = ""
	if len(data) > 65536 || common.UnmarshalStrict(data, &c) != nil {
		return nil, errInvalid
	}
	if c.Mode != "observe" && c.Mode != "enforce" && c.Mode != "off" {
		return nil, errInvalid
	}
	if c.IdleSeconds < 1 || c.IdleSeconds > 86400 || c.MaxMS < 1 || c.MaxMS > 15000 ||
		c.MaxWaiters < 1 || c.MaxWaiters > 100 || len(c.Groups) == 0 || len(c.Groups) > 128 {
		return nil, errInvalid
	}
	for _, g := range c.Groups {
		if (!strings.HasPrefix(g, "carpool-") && !strings.HasPrefix(g, "cptm-")) || strings.ContainsAny(strings.TrimSuffix(g, "*"), "* \t\n\r") {
			return nil, errInvalid
		}
	}
	for _, t := range []Tier{c.Tier1, c.Tier2} {
		if t.Streak < 1 || t.Streak > 10080 || t.Requests < 1 || t.Requests > 100000 || t.Busy < 1 || t.Busy > 10080 ||
			len(t.Delay) != 2 || t.Delay[0] < 1 || t.Delay[0] > t.Delay[1] || t.Delay[1] > 15000 || t.Gap < 1 || t.Gap > 15000 {
			return nil, errInvalid
		}
	}
	a, b := c.Tier1, c.Tier2
	if a.Fast <= 0 || b.Extreme <= 0 || a.Hour <= 0 || b.ExtremeHour <= 0 ||
		a.Fast > 10080 || b.Extreme > 10080 || a.Hour > 100000 || b.ExtremeHour > 100000 ||
		a.Extreme != 0 || a.ExtremeHour != 0 || b.Fast != 0 || b.Hour != 0 {
		return nil, errInvalid
	}
	p := &policy{Config: c, enforce: map[int]bool{}, exempt: map[int]bool{}, changed: make(chan struct{})}
	for _, u := range c.Enforce {
		if u <= 0 {
			return nil, errInvalid
		}
		p.enforce[u] = true
	}
	for _, u := range c.Exempt {
		if u <= 0 {
			return nil, errInvalid
		}
		p.exempt[u] = true
	}
	if c.Mode == "off" {
		return nil, nil
	}
	return p, nil
}

// Configure publishes an immutable snapshot. Missing / invalid config is
// always pass-through, including when a previously active file disappears.
func (e *Engine) Configure(data []byte) error {
	next, err := compile(data)
	e.mu.Lock()
	defer e.mu.Unlock()
	old := e.policy.Load()
	if old == nil && next == nil || old != nil && next != nil && reflect.DeepEqual(old.Config, next.Config) {
		return err
	}
	e.policy.Store(next)
	if old != nil {
		close(old.changed)
	}
	e.totals.Mode = "off"
	if next != nil {
		e.totals.Mode = next.Mode
	}
	for _, s := range e.seats {
		// Preserve outstanding reservations across unrelated hot changes.
		if next == nil || old == nil || next.Mode != old.Mode {
			s.release = time.Time{}
		}
		s.simulated = time.Time{}
	}
	return err
}

func load(name string) []byte {
	if !filepath.IsAbs(name) {
		return nil
	}
	st, err := os.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65536 {
		return nil
	}
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil
	}
	return data
}

// Run polls a bounded local file outside the request path. A byte comparison
// also detects atomic replacements with identical size / timestamps.
func (e *Engine) Run(ctx context.Context, path string, report func(string, bool)) {
	var last []byte
	first := true
	reload := func() {
		fileMu.Lock()
		defer fileMu.Unlock()
		b := load(path)
		if !first && bytes.Equal(last, b) {
			return
		}
		first = false
		last = b
		err := e.Configure(b)
		if report != nil {
			report(e.Snapshot().Mode, err != nil)
		}
	}
	reload()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reload()
			e.Sweep()
		}
	}
}
