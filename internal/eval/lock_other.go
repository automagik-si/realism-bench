//go:build !unix

package eval

import "context"

// Only Unix has the lock. Elsewhere, whoever starts two evaluations of one run at the same time must wait
// for the first one.
func acquireEvalLock(_ context.Context, _ string, _ func(string)) (func(), error) {
	return func() {}, nil
}
