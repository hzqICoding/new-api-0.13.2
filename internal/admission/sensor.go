package admission

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Pressure is local to this scheduler. No account, user or host identifiers
// are exported. Swap occupancy by itself never controls admission.
type Pressure struct {
	Slots           int
	Stale           bool
	AvailableBytes  int64
	Some10, Full10  float64
	Samples, Errors uint64
}

type sensor struct {
	Pressure
	last, recovering time.Time
	some, full       int
}

func (p *sensor) expire(now time.Time) {
	if p.last.IsZero() || now.Sub(p.last) <= 10*time.Second {
		return
	}
	p.Stale = true
	p.Slots = min(p.Slots, 1)
	p.reset()
}
func (p *sensor) reset() {
	p.some, p.full = 0, 0
	p.recovering = time.Time{}
}

func (p *sensor) update(now time.Time, avail int64, some, full float64, err error) {
	if err == nil {
		p.sample(now, avail, some, full)
		return
	}
	p.Errors++
	p.reset()
	if p.last.IsZero() {
		p.Stale = true
		p.Slots = min(p.Slots, 1)
	}
	// A failed PSI read must not discard an independently observed low
	// memory signal. Partial data can restrict admission, never recover it.
	if avail >= 0 {
		p.AvailableBytes = avail
		if avail < 1024*MiB {
			p.Slots = 0
		} else if avail < 1536*MiB {
			p.Slots = min(p.Slots, 1)
		}
	}
	p.expire(now)
}

func (p *sensor) sample(now time.Time, avail int64, some, full float64) {
	p.expire(now)
	if now.Sub(p.last) > 2*time.Second {
		p.reset()
	}
	p.last, p.Stale = now, false
	p.AvailableBytes, p.Some10, p.Full10 = avail, some, full
	p.Samples++
	if some >= 5 {
		p.some++
	} else {
		p.some = 0
	}
	if full >= 1 {
		p.full++
	} else {
		p.full = 0
	}
	switch {
	case avail < 1024*MiB || p.full >= 3:
		p.Slots = 0
	case avail < 1536*MiB || p.some >= 3:
		p.Slots = min(p.Slots, 1)
	}
	// Recovery is sequential. A pause can recover to one slot while
	// available memory is still below the normal two-slot threshold.
	floor := int64(1792) * MiB
	if p.Slots == 0 {
		floor = 1280 * MiB
	}
	if p.Slots == 2 || avail <= floor || some >= 5 || full >= 1 {
		p.recovering = time.Time{}
	} else if p.recovering.IsZero() {
		p.recovering = now
	} else if now.Sub(p.recovering) >= 30*time.Second {
		p.Slots++
		p.recovering = time.Time{}
	}
}

// Start runs one sampler for the default process-wide instance. New
// instances may be started separately in isolated tests.
func Start(ctx context.Context) { Default.Start(ctx) }

func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	file := os.Getenv("NEWAPI_ADMISSION_CONFIG_FILE")
	s.poll(file)
	go func() {
		defer func() { s.mu.Lock(); s.running = false; s.mu.Unlock() }()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				s.poll(file)
			}
		}
	}()
}

func (s *Scheduler) poll(file string) {
	// All filesystem and parsing work is outside the scheduler mutex.
	avail, some, full, sampleErr := readPressure()
	var cfg Config
	var cfgErr error
	if file != "" {
		cfg, cfgErr = readConfig(file)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.pressure.update(now, avail, some, full, sampleErr)
	if cfgErr != nil {
		s.configErrors++
	} else if file != "" {
		s.cfg = cfg
	}
	s.dispatch(now)
}

var invalidSample = errors.New("admission: invalid pressure sample")
var invalidConfig = errors.New("admission: invalid policy file")

// A single line: off | observe | enforce <8|16> <3|4|5>. Require an
// explicit threshold to enforce. Invalid updates retain the last policy.
func readConfig(path string) (Config, error) {
	if !filepath.IsAbs(path) {
		return Config{}, invalidConfig
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0022 != 0 || fi.Size() > 128 {
		return Config{}, invalidConfig
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, invalidConfig
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) {
		return Config{}, invalidConfig
	}
	raw, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil || len(raw) > 128 {
		return Config{}, invalidConfig
	}
	return parseConfig(string(raw))
}

func parseConfig(raw string) (Config, error) {
	parts := strings.Fields(raw)
	if len(parts) == 1 && (parts[0] == "observe" || parts[0] == "off") {
		return Config{Mode: Mode(parts[0]), ThresholdMiB: 16, Wait: 4 * time.Second}, nil
	}
	if len(parts) == 3 && parts[0] == "enforce" {
		threshold, e1 := strconv.Atoi(parts[1])
		seconds, e2 := strconv.Atoi(parts[2])
		if e1 == nil && e2 == nil && (threshold == 8 || threshold == 16) && seconds >= 3 && seconds <= 5 {
			return Config{Mode: Enforce, ThresholdMiB: threshold, Wait: time.Duration(seconds) * time.Second}, nil
		}
	}
	return Config{}, invalidConfig
}

func memoryAvailable(data string) (int64, error) {
	for line := range strings.SplitSeq(data, "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[2] == "kB" {
			n, err := strconv.ParseInt(parts[1], 10, 64)
			if err == nil && n >= 0 && n <= math.MaxInt64/1024 {
				return n * 1024, nil
			}
		}
	}
	return 0, invalidSample
}

func psi(data string) (some, full float64, err error) {
	some, full = -1, -1
	for line := range strings.SplitSeq(data, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 2 || !strings.HasPrefix(parts[1], "avg10=") {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimPrefix(parts[1], "avg10="), 64)
		if err != nil || math.IsNaN(n) || n < 0 || n > 100 {
			return 0, 0, invalidSample
		}
		switch parts[0] {
		case "some":
			some = n
		case "full":
			full = n
		}
	}
	if some < 0 || full < 0 {
		return 0, 0, invalidSample
	}
	return some, full, nil
}

func readPressure() (int64, float64, float64, error) {
	return loadPressure(os.ReadFile)
}

// Prefer the tighter visible bound. A container's cgroup namespace normally
// exposes its own limits at /sys/fs/cgroup; v1 lacks per-cgroup PSI.
func loadPressure(read func(string) ([]byte, error)) (int64, float64, float64, error) {
	mem, err := read("/proc/meminfo")
	if err != nil {
		return -1, 0, 0, invalidSample
	}
	avail, err := memoryAvailable(string(mem))
	if err != nil {
		return -1, 0, 0, err
	}
	const root = "/sys/fs/cgroup/"
	for _, names := range [][2]string{{"memory.max", "memory.current"}, {"memory/memory.limit_in_bytes", "memory/memory.usage_in_bytes"}} {
		raw, err := read(root + names[0])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return avail, 0, 0, invalidSample
		}
		if strings.TrimSpace(string(raw)) == "max" {
			break
		}
		limit, e1 := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		used, e2 := read(root + names[1])
		current, e3 := strconv.ParseInt(strings.TrimSpace(string(used)), 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || limit < 0 || current < 0 {
			return avail, 0, 0, invalidSample
		}
		avail = min(avail, max(0, limit-current))
		break
	}
	pressure, err := read("/proc/pressure/memory")
	if err != nil {
		return avail, 0, 0, invalidSample
	}
	some, full, err := psi(string(pressure))
	if err != nil {
		return avail, 0, 0, err
	}
	local, err := read(root + "memory.pressure")
	if err == nil {
		a, b, e := psi(string(local))
		if e != nil {
			return avail, 0, 0, e
		}
		some, full = max(some, a), max(full, b)
	} else if !errors.Is(err, os.ErrNotExist) {
		return avail, 0, 0, invalidSample
	}
	return avail, some, full, nil
}
