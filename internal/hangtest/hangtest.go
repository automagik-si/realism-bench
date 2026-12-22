// Package hangtest lets a test stop a call that is blocked for ever, such as an open of a FIFO that
// nobody writes to, without failing one that is only slow.
package hangtest

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// limit only has to end a hang. It is far above what any of these calls takes, because a busy CI machine
// can need seconds for work that normally takes milliseconds.
const limit = time.Minute

// TimedOut delivers once a call has taken so long that it must be blocked.
func TimedOut() <-chan time.Time {
	return time.After(limit)
}

// Fatalf fails the test after TimedOut and prints what the goroutines of this module are doing.
func Fatalf(t testing.TB, format string, args ...any) {
	t.Helper()
	buf := make([]byte, 4<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var ours []string
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "/realism-bench/") {
			ours = append(ours, stack)
		}
	}
	t.Logf("still running after %v:\n%s", limit, strings.Join(ours, "\n\n"))
	t.Fatalf(format, args...)
}
