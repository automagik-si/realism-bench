package runner

import (
	"os"
	"testing"
)

// TestMain turns the agent sandbox off by default, so tests with fake agents run on hosts
// without bubblewrap. Sandbox tests ask for it explicitly.
func TestMain(m *testing.M) {
	_ = os.Setenv("REALISM_BENCH_SANDBOX", "off")
	os.Exit(m.Run())
}
