package cli

import (
	"os"
	"testing"
)

// asCLIEnv makes the test binary behave as realism-bench, so an agent in a test can call it.
const asCLIEnv = "RB_TEST_AS_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(asCLIEnv) == "1" {
		Main("realism-bench", "test", os.Args)
		os.Exit(0)
	}
	// Tests with fake agents must run on hosts without bubblewrap; sandbox tests opt in.
	_ = os.Setenv("REALISM_BENCH_SANDBOX", "off")
	os.Exit(m.Run())
}
