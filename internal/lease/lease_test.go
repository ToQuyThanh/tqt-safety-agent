package lease

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestHoldRenewsAndReleaseRemoves(t *testing.T) {
	defer goleak.VerifyNone(t)
	p := Path(t.TempDir(), "abcdef012345")
	h, err := Hold(p, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	// Renewed every 20ms: a 100ms timeout must never fire while it is held.
	if lost, ok := Watch(ctx, p, 10*time.Millisecond, 100*time.Millisecond); ok {
		t.Fatalf("lease lost while renewed: %+v", lost)
	}
	h.Release()
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("lease file left after Release: %v", err)
	}
}

func TestStopIsSeenAndKeptOnRelease(t *testing.T) {
	defer goleak.VerifyNone(t)
	p := Path(t.TempDir(), "abcdef012345")
	h, err := Hold(p, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	h.Stop("SIGHUP")
	h.Release()
	lost, ok := Watch(context.Background(), p, 5*time.Millisecond, time.Hour)
	if !ok || lost.Sig != "SIGHUP" {
		t.Fatalf("got %+v %v, want SIGHUP", lost, ok)
	}
}

func TestStaleAndMissingLeaseIsLost(t *testing.T) {
	for _, missing := range []bool{false, true} {
		p := filepath.Join(t.TempDir(), "lease")
		if !missing {
			if err := os.WriteFile(p, []byte("alive 3\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t0 := time.Now()
		lost, ok := Watch(context.Background(), p, 10*time.Millisecond, 80*time.Millisecond)
		if !ok || lost.Sig != "" || !strings.Contains(lost.Msg, "no heartbeat") {
			t.Fatalf("missing=%v: got %+v %v", missing, lost, ok)
		}
		if d := time.Since(t0); d < 80*time.Millisecond {
			t.Fatalf("missing=%v: lost after %v, before the timeout", missing, d)
		}
	}
}
