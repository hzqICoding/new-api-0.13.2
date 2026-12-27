package writerlease

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestLostLeaseStopsInSixtySeconds(t *testing.T) {
	if os.Getenv("LEASE_REALTIME_LAB") != "1" {
		t.Skip("opt-in one minute test")
	}
	if os.Getenv("LEASE_CHILD") == "1" {
		db, g := testLease(t)
		if err := g.Start(context.Background(), func(string) {}, func() { os.Exit(75) }); err != nil {
			os.Exit(72)
		}
		if db.Close() != nil {
			os.Exit(73)
		}
		time.Sleep(65 * time.Second)
		os.Exit(74)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestLostLeaseStopsInSixtySeconds$")
	c.Env = append(os.Environ(), "LEASE_CHILD=1")
	start := time.Now()
	err := c.Run()
	elapsed := time.Since(start)
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 75 || elapsed < 59*time.Second || elapsed > 64*time.Second {
		t.Fatalf("did not stop at deadline: %v %v", elapsed, err)
	}
	t.Logf("guarded process exited after %s, exit=75", elapsed)
}
