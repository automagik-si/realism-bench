//go:build unix

package runstore

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// priorJudgeJSON is an earlier, valid judge.json that a failed save must leave untouched.
const priorJudgeJSON = `{
  "run_id": "t/x",
  "judge_harness": "claude",
  "judge_model": "claude-opus-5-5",
  "judged_at": "2026-12-01T10:00:00Z",
  "overall": 87,
  "summary": "Earlier Claude verdict.",
  "criteria": [{"id": "c", "score": 8.7, "notes": "n"}]
}
`

// saveJudgeHelperEnv names the run directory the helper process saves a judge report into.
const saveJudgeHelperEnv = "LMARK_TEST_SAVEJUDGE_FSIZE_DIR"

// newJudgeReport returns a report whose JSON is far larger than the helper's file size limit.
func newJudgeReport() JudgeReport {
	return JudgeReport{
		RunID:        "t/x",
		JudgeHarness: "agy",
		JudgeModel:   "gemini-4-neon-medium",
		Overall:      92,
		Summary:      strings.Repeat("new verdict ", 512),
		Criteria:     []CriterionScore{{ID: "c", Score: 9.2, Notes: "n"}},
	}
}

// seedJudgeDir creates a run directory holding priorJudgeJSON and returns the store and dir.
func seedJudgeDir(t *testing.T) (*Store, string) {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, dir, err := st.NewRunDir("t", "omp", "m")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "judge.json"), []byte(priorJudgeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return st, dir
}

// assertPriorJudgeKept fails unless judge.json still holds priorJudgeJSON exactly and no
// .judge.json.tmp-* file is left in dir.
func assertPriorJudgeKept(t *testing.T, dir string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "judge.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != priorJudgeJSON {
		t.Fatalf("judge.json changed by a failed save:\n%s\nwant:\n%s", got, priorJudgeJSON)
	}
	if tmps, _ := filepath.Glob(filepath.Join(dir, ".judge.json.tmp-*")); len(tmps) != 0 {
		t.Fatalf("temp files left behind: %v", tmps)
	}
}

// TestSaveJudgeHelperProcess is not a test: TestSaveJudgeFileSizeLimitKeepsPriorVerdict runs
// it in a child process whose file size limit (RLIMIT_FSIZE) is far below the report size, so
// the write fails part way, as it would on a full disk.
func TestSaveJudgeHelperProcess(t *testing.T) {
	dir := os.Getenv(saveJudgeHelperEnv)
	if dir == "" {
		t.Skip("helper process only")
	}
	signal.Ignore(syscall.SIGXFSZ) // report EFBIG from write instead of killing the process
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		fmt.Println("getrlimit:", err)
		os.Exit(2)
	}
	lim.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		fmt.Println("setrlimit:", err)
		os.Exit(2)
	}
	err := (&Store{}).SaveJudge(dir, newJudgeReport())
	if err == nil {
		fmt.Println("SaveJudge succeeded past the file size limit")
		os.Exit(3)
	}
	fmt.Println("SaveJudge error:", err)
	os.Exit(0)
}

// TestSaveJudgeFileSizeLimitKeepsPriorVerdict saves a judge report in a child process that
// cannot write more than 64 bytes to any file. The save must fail without truncating the
// existing judge.json and without leaving its temp file behind.
func TestSaveJudgeFileSizeLimitKeepsPriorVerdict(t *testing.T) {
	_, dir := seedJudgeDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSaveJudgeHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), saveJudgeHelperEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper process: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "SaveJudge error:") {
		t.Fatalf("helper process did not report a SaveJudge error:\n%s", out)
	}
	assertPriorJudgeKept(t, dir)
}

// TestSaveJudgeReadOnlyDirKeepsPriorVerdict saves into a run directory that cannot take a new
// file. The save must fail and leave judge.json and the directory as they were.
func TestSaveJudgeReadOnlyDirKeepsPriorVerdict(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	st, dir := seedJudgeDir(t)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := st.SaveJudge(dir, newJudgeReport()); err == nil {
		t.Fatal("SaveJudge into a read-only dir succeeded")
	}
	assertPriorJudgeKept(t, dir)
}

// TestSaveJudgeReplacesAtomically checks a successful save replaces judge.json with a fresh
// regular 0644 file (a new inode, never written in place) and leaves no temp file behind.
func TestSaveJudgeReplacesAtomically(t *testing.T) {
	st, dir := seedJudgeDir(t)
	path := filepath.Join(dir, "judge.json")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rep := newJudgeReport()
	if err := st.SaveJudge(dir, rep); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode().Perm() != 0o644 {
		t.Fatalf("judge.json not a regular 0644 file: %v %v", after, err)
	}
	if os.SameFile(before, after) {
		t.Fatal("judge.json was written in place, not replaced")
	}
	var got JudgeReport
	if err := readJSON(path, &got); err != nil || got.Overall != 92 || got.Summary != rep.Summary {
		t.Fatalf("saved report %+v (err %v), want the new verdict", got, err)
	}
	if tmps, _ := filepath.Glob(filepath.Join(dir, ".judge.json.tmp-*")); len(tmps) != 0 {
		t.Fatalf("temp files left behind: %v", tmps)
	}
}
