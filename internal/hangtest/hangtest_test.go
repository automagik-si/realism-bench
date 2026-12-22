package hangtest

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type recorder struct {
	testing.TB
	out strings.Builder
}

func (r *recorder) Helper()                           {}
func (r *recorder) Logf(format string, args ...any)   { fmt.Fprintf(&r.out, format+"\n", args...) }
func (r *recorder) Fatalf(format string, args ...any) { fmt.Fprintf(&r.out, "FATAL "+format, args...) }

func blockedReader(started, release chan struct{}) {
	close(started)
	<-release
}

func TestFatalfPrintsTheBlockedCall(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	go blockedReader(started, release)
	<-started

	r := &recorder{TB: t}
	Fatalf(r, "read blocked on %s", "pipe")
	out := r.out.String()
	if !strings.Contains(out, "hangtest.blockedReader") || !strings.HasSuffix(out, "FATAL read blocked on pipe") {
		t.Fatalf("want the blocked call and the message, got:\n%s", out)
	}
}

func TestTimedOutDoesNotDeliverAtOnce(t *testing.T) {
	select {
	case <-TimedOut():
		t.Fatal("TimedOut delivered at once")
	case <-time.After(10 * time.Millisecond):
	}
}
