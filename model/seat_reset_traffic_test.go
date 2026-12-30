package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Sustained traffic under Go's virtual clock, no network or billable requests.
// A failed drain may release waiters, but may never cancel a running stream.
func TestResetV2LongStreamsAndTwelveRPM(t *testing.T) {
	for _, seconds := range []int{25, 70, 150} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const uid = 139701
				start := time.Now()
				for range 3 {
					done := BeginSeatRelay(uid)
					if done == nil {
						t.Fatal("admit")
					}
					go func() { time.Sleep(time.Duration(seconds) * time.Second); done() }()
				}
				result := make(chan error, 1)
				go func() {
					_, err := beginBarrier(context.Background(), uid, "test", start.Unix()+300, 15*time.Second)
					result <- err
				}()
				synctest.Wait()
				ready := make(chan error, 12)
				for i := range 12 {
					go func() {
						time.Sleep(time.Duration(i) * 5 * time.Second)
						ready <- WaitSeatReset(context.Background(), uid, time.Now().Add(20*time.Second))
					}()
				}
				if err := <-result; !errors.Is(err, ErrSeatResetBusy) || time.Since(start) != 15*time.Second || !seatActive(uid) {
					t.Fatal("early stop or drain overrun", err)
				}
				for range 12 {
					if err := <-ready; err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(max(0, start.Add(time.Duration(seconds+1)*time.Second).Sub(time.Now())))
				synctest.Wait()
				if seatActive(uid) || resetGates[uid] != nil || len(resetQueues[uid]) > 0 {
					t.Fatal("pending gate or leaked admission")
				}
			})
		})
	}
}

func TestResetV2IndependentWindowFences(t *testing.T) {
	in, _ := resetFixture(t)
	in.CycleStart = time.Now().Unix() - 20
	in.WindowSeconds = 18000
	first := issue139(t, in)
	do139(t, first, "apply", "applied")
	do139(t, first, "release", "applied")
	in.CycleStart -= 60
	in.OperationID = strings.Repeat("b", 32)
	in.BusinessKey = strings.Repeat("f", 64)
	do139(t, in, "prepare", "conflict")
	in.WindowSeconds = 604800
	weekly := issue139(t, in)
	do139(t, weekly, "apply", "applied")
}
