package common

import (
	"net/netip"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// Run separately from other benchmarks with -benchtime=1x. The old
// 20,000-IP control intentionally allocates about 320 MiB. Only distinct
// keys are submitted, so this is the complete old admission allocation.
func legacyRateLimitAdmission(store map[string]*[]int64, key string, limit int) {
	s := make([]int64, 0, limit)
	store[key] = &s
	*store[key] = append(*store[key], time.Now().Unix())
}

func BenchmarkRateLimitMemory(b *testing.B) {
	for _, tc := range []struct {
		legacy bool
		ips    int
	}{
		{true, 20000}, {false, 20000}, {false, 100000},
	} {
		name := "bounded"
		if tc.legacy {
			name = "legacy"
		}
		b.Run(name+"/"+strconv.Itoa(tc.ips), func(b *testing.B) {
			if b.N != 1 {
				b.Skip("memory snapshot requires -benchtime=1x")
			}
			b.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "32768")
			runtime.GC()
			var mem runtime.MemStats
			runtime.ReadMemStats(&mem)
			baseline := mem.HeapAlloc
			sampledPeak := baseline
			var old map[string]*[]int64
			var l InMemoryRateLimiter
			if tc.legacy {
				old = make(map[string]*[]int64)
			} else {
				l.Init(1200 * time.Second)
				defer l.Close()
			}
			b.ResetTimer()
			for i := range tc.ips {
				ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String()
				if tc.legacy {
					legacyRateLimitAdmission(old, "GA"+ip, 1800)
					legacyRateLimitAdmission(old, "CT"+ip, 20)
				} else if !l.Request("GA"+ip, 1800, 180) || !l.Request("CT"+ip, 20, 1200) {
					b.Fatal("unexpected cold rejection")
				}
				if (i+1)%1024 == 0 || i+1 == tc.ips {
					runtime.ReadMemStats(&mem)
					sampledPeak = max(sampledPeak, mem.HeapAlloc)
				}
			}
			b.StopTimer()
			runtime.GC()
			runtime.ReadMemStats(&mem)
			live := mem.HeapAlloc
			keys := len(old)
			now := time.Now().Unix() + 1201
			if tc.legacy {
				for k, q := range old {
					if now-(*q)[len(*q)-1] > 1200 {
						delete(old, k)
					}
				}
			} else {
				stats := l.Stats()
				keys = stats.Keys
				if keys != min(tc.ips*2, 32768) || stats.PeakKeys != keys || stats.Evictions != uint64(tc.ips*2-keys) {
					b.Fatalf("bad capacity stats %+v", stats)
				}
				b.ReportMetric(float64(stats.Evictions), "evictions")
				l.mutex.Lock()
				l.sweep(now)
				l.mutex.Unlock()
				if l.Stats().Rebuilds != 1 {
					b.Fatal("no map rebuild")
				}
			}
			runtime.GC()
			runtime.ReadMemStats(&mem)
			if len(old)+l.Len() != 0 {
				b.Fatal("incomplete expiry")
			}
			b.ReportMetric(float64(keys), "peak-keys")
			b.ReportMetric(float64(len(old)+l.Len()), "after-keys")
			b.ReportMetric(float64(sampledPeak-baseline)/(1<<20), "sampled-peak-MiB")
			b.ReportMetric(float64(int64(live)-int64(baseline))/(1<<20), "live-MiB")
			b.ReportMetric(float64(int64(mem.HeapAlloc)-int64(baseline))/(1<<20), "after-MiB")
			runtime.KeepAlive(old)
			runtime.KeepAlive(&l)
		})
	}
}
