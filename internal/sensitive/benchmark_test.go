package sensitive

import (
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

const bigSegment = 64 << 20

// When the offline fixture is not installed a small portable fixture lets
// other developers run the same five workloads without any production data.
func benchmarkPolicy(t testing.TB) (*Matcher, string) {
	t.Helper()
	rules := os.Getenv("WP112_SYNTHETIC_ONLY")
	if rules == "" {
		rules = "kw91f2\n!edge112\n!!deny112\n-allow kw91f2"
	}
	m, err := Compile(rules)
	if err != nil {
		t.Fatal("fixture compile failed")
	}
	for word := range strings.SplitSeq(rules, "\n") {
		if len(word) < 4 || len(word) > 8 {
			continue
		}
		ascii := true
		for _, r := range word {
			if !alphaNum(r) {
				ascii = false
				break
			}
		}
		if ascii && m.Scan(word).Blocked && m.Scan("Do not use "+word+".").ExemptHits == 1 {
			return m, word
		}
	}
	t.Fatal("missing isolated benchmark keyword")
	return nil, ""
}

func benchmarkSegment(kind, word string) string {
	switch kind {
	case "Miss":
		return strings.Repeat("plain sample 01.", bigSegment/16)
	case "DenseExempt":
		phrase := "Do not use " + word + ". "
		return strings.Repeat(phrase, bigSegment/len(phrase)) + strings.Repeat(" ", bigSegment%len(phrase))
	case "TailBlock":
		return strings.Repeat(" ", bigSegment-len(word)) + word
	case "Unpunctuated":
		return strings.Repeat("a", bigSegment)
	case "RingBoundary":
		// Last full boundary. The hit spans offset 511 -> 0, with enough lookahead.
		return strings.Repeat(" ", bigSegment-windowSize-2) + word + strings.Repeat(" ", windowSize+2-len(word))
	default:
		panic("bad scenario")
	}
}

func BenchmarkPromptScan64MiB(b *testing.B) {
	m, word := benchmarkPolicy(b)
	for _, kind := range []string{"Miss", "DenseExempt", "TailBlock", "Unpunctuated", "RingBoundary"} {
		b.Run(kind, func(b *testing.B) {
			segment := benchmarkSegment(kind, word)
			if len(segment) != bigSegment {
				b.Fatal("unexpected fixture length")
			}
			b.ReportAllocs()
			b.SetBytes(bigSegment)
			b.ResetTimer()
			for range b.N {
				result := m.Scan(segment)
				if result.Blocked != (kind == "TailBlock" || kind == "RingBoundary") || (kind == "DenseExempt" && result.ExemptHits != bigSegment/len("Do not use "+word+". ")) {
					b.Fatal("unexpected decision")
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(unsafe.Sizeof(scanner{})), "scanner-bytes")
			b.ReportMetric(float64(m.RuleCount()), "rules")
		})
	}
}

// Sample separately so instrumentation and fixture preparation do not enter
// benchmark timings. HeapAlloc excludes the scanner's fixed-size stack frame.
func TestPromptScan64MiBHeap(t *testing.T) {
	if testing.Short() || os.Getenv("RUN_PROMPT_HEAP") != "1" {
		t.Skip("explicit heap sampling only")
	}
	m, word := benchmarkPolicy(t)
	for _, kind := range []string{"Miss", "DenseExempt", "TailBlock", "Unpunctuated", "RingBoundary"} {
		segment := benchmarkSegment(kind, word)
		done := make(chan struct{})
		ready := make(chan struct{})
		stopped := make(chan struct{})
		var high atomic.Uint64
		var count atomic.Int64
		go func() {
			defer close(stopped)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			close(ready)
			var mem runtime.MemStats
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					runtime.ReadMemStats(&mem)
					if high.Load() < mem.HeapAlloc {
						high.Store(mem.HeapAlloc)
					}
					count.Add(1)
				}
			}
		}()
		<-ready
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		high.Store(before.HeapAlloc)
		result := m.Scan(segment)
		runtime.ReadMemStats(&after)
		close(done)
		<-stopped
		runtime.KeepAlive(segment)
		if result.Blocked != (kind == "TailBlock" || kind == "RingBoundary") {
			t.Fatal("unexpected decision")
		}
		peak := max(after.HeapAlloc, high.Load())
		t.Logf("heap case=%s baseline=%d peak=%d delta=%d allocated=%d samples=%d", kind, before.HeapAlloc, peak, peak-before.HeapAlloc, after.TotalAlloc-before.TotalAlloc, count.Load())
	}
}
