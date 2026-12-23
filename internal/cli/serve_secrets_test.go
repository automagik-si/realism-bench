package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const cliHelperEnv = "LMARK_TEST_CLI_HELPER_ARGS"

// TestCLIHelperProcess runs the real CLI entry point in a subprocess of the compiled test binary.
// It does nothing unless the parent test sets cliHelperEnv.
func TestCLIHelperProcess(t *testing.T) {
	raw, ok := os.LookupEnv(cliHelperEnv)
	if !ok {
		t.Skip("helper process only")
	}
	Main("lmark", "test", append([]string{"lmark"}, strings.Split(raw, "\x1f")...))
	os.Exit(0)
}

// runCLI runs `lmark <args...>` in a fresh process with only env (plus PATH and a scratch HOME).
func runCLI(t *testing.T, env map[string]string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCLIHelperProcess$", "-test.count=1")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + os.TempDir(), cliHelperEnv + "=" + strings.Join(args, "\x1f")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("lmark %v did not exit (it must never reach listen): %s %s", args, out.String(), errb.String())
	}
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

var syntheticSecrets = map[string]string{
	"REALISM_BENCH_VOTER_SALT":         "synthetic-voter-salt-9f8e7d6c5b4a",
	"REALISM_BENCH_OIDC_CLIENT_SECRET": "synthetic-client-secret-1a2b3c4d",
	"REALISM_BENCH_SUBMIT_TOKEN":       "synthetic-submit-token-5e6f7a8b",
	"LMARK_SUBMIT_TOKEN":               "synthetic-lmark-token-0c1d2e3f",
}

func assertNoSyntheticSecret(t *testing.T, what, s string) {
	t.Helper()
	for k, v := range syntheticSecrets {
		if strings.Contains(s, v) {
			t.Fatalf("%s leaks %s: %s", what, k, s)
		}
	}
}

// HIGH #1: --help and flag errors print flag defaults; no env secret may ever be among them.
func TestServeHelpAndFlagErrorsNeverPrintSecrets(t *testing.T) {
	for _, cmd := range []string{"serve", "view"} {
		for _, tc := range []struct {
			args     []string
			wantCode int
		}{
			{[]string{cmd, "--help"}, 0},
			{[]string{cmd, "-h"}, 0},
			{[]string{cmd, "--unknown-flag"}, 2},
			{[]string{cmd, "--addr"}, 2},
			{[]string{cmd, "--require-verified-votes=maybe"}, 2},
		} {
			stdout, stderr, code := runCLI(t, syntheticSecrets, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", tc.args, code, tc.wantCode, stdout, stderr)
			}
			if !strings.Contains(stdout+stderr, "-voter-salt") || !strings.Contains(stdout+stderr, "-oidc-client-secret") {
				t.Fatalf("%v: expected flag usage output, got stdout=%q stderr=%q", tc.args, stdout, stderr)
			}
			assertNoSyntheticSecret(t, strings.Join(tc.args, " ")+" stdout", stdout)
			assertNoSyntheticSecret(t, strings.Join(tc.args, " ")+" stderr", stderr)
		}
	}
}

// HIGH #2: a partial override fails closed with a clear error before the server listens.
func TestServePartialOIDCConfigFailsBeforeListening(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"only jwks url": {"REALISM_BENCH_OIDC_JWKS_URL": "https://id.example.test/jwks"},
		"only token url + secrets": {
			"REALISM_BENCH_OIDC_TOKEN_URL":     "https://id.example.test/token",
			"REALISM_BENCH_VOTER_SALT":         syntheticSecrets["REALISM_BENCH_VOTER_SALT"],
			"REALISM_BENCH_OIDC_CLIENT_SECRET": syntheticSecrets["REALISM_BENCH_OIDC_CLIENT_SECRET"],
		},
	} {
		stdout, stderr, code := runCLI(t, env, "serve", "--addr", "127.0.0.1:0")
		if code == 0 || !strings.Contains(stderr, "partial Automagik ID configuration") || strings.Contains(stdout, "http://") {
			t.Fatalf("%s: want a fail-closed exit before listening, got %d\nstdout: %s\nstderr: %s", name, code, stdout, stderr)
		}
		assertNoSyntheticSecret(t, name+" stdout", stdout)
		assertNoSyntheticSecret(t, name+" stderr", stderr)
	}
}

// The public server says at its start whether the records of v2.3 are there. The local view does not.
func TestServeLogsItsScoringRecords(t *testing.T) {
	for cmd, want := range map[string]bool{"serve": true, "view": false} {
		_, stderr, _ := runCLI(t, map[string]string{"REALISM_BENCH_HOME": t.TempDir()}, cmd, "--addr", "127.0.0.1:99999") // no such port, so it stops
		if strings.Contains(stderr, "corrections.jsonl is missing") != want || !strings.Contains(stderr, "99999") {
			t.Errorf("%s logged %q", cmd, stderr)
		}
	}
}

// An explicitly blank Automagik ID flag fails before the server listens, never in anonymous mode.
func TestServeBlankAuthFlagFailsBeforeListening(t *testing.T) {
	for _, name := range []string{
		"oidc-issuer", "oidc-jwks-url", "oidc-audiences", "voter-salt", "oidc-client-id",
		"oidc-client-secret", "oidc-authorize-url", "oidc-token-url", "oidc-redirect-uri",
	} {
		for _, blank := range []string{"", "   "} {
			args := []string{"serve", "--addr", "127.0.0.1:0", "--" + name + "=" + blank}
			stdout, stderr, code := runCLI(t, syntheticSecrets, args...)
			if code == 0 || !strings.Contains(stderr, "--"+name+" must not be empty") || strings.Contains(stdout, "http://") {
				t.Fatalf("%v: want a fail-closed exit before listening, got %d\nstdout: %s\nstderr: %s", args, code, stdout, stderr)
			}
			assertNoSyntheticSecret(t, name+" stdout", stdout)
			assertNoSyntheticSecret(t, name+" stderr", stderr)
		}
	}
}
