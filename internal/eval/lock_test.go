package eval

import (
	"context"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/hangtest"
)

func TestAcquireEvalLockSerializesParallelEval(t *testing.T) {
	dir := t.TempDir()
	release1, err := acquireEvalLock(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}

	waiting := make(chan struct{}) // closed when the second caller has found the lock taken
	acquired2 := make(chan func(), 1)
	go func() {
		rel, err := acquireEvalLock(context.Background(), dir, func(string) {
			close(waiting)
		})
		if err == nil {
			acquired2 <- rel
		}
	}()

	select {
	case rel := <-acquired2:
		rel()
		release1()
		t.Fatalf("second caller acquired lock while first still held it")
	case <-waiting:
	case <-hangtest.TimedOut():
		release1()
		hangtest.Fatalf(t, "expected second caller to invoke onProgress while waiting")
	}
	// Wait briefly to confirm second caller blocks while first holds the lock
	select {
	case rel := <-acquired2:
		rel()
		release1()
		t.Fatalf("second caller acquired lock while first still held it")
	case <-time.After(150 * time.Millisecond):
	}

	release1()
	select {
	case rel2 := <-acquired2:
		rel2()
	case <-hangtest.TimedOut():
		hangtest.Fatalf(t, "second caller did not acquire lock after release")
	}
}
