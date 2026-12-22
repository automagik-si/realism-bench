package server_test

import (
	"os"
	"testing"
)

// TestMain turns the agent sandbox off, so runs with fake agents work on hosts without bubblewrap.
func TestMain(m *testing.M) {
	_ = os.Setenv("REALISM_BENCH_SANDBOX", "off")
	os.Exit(m.Run())
}
