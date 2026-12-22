package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The tests below try one escape each. They use a throwaway home and fake secrets, and every
// probe reports only whether its fake secret was found, never what else it read.

// environScan says whether the text $1 is in the environment of any process directory after it.
const environScan = `needle=$1; shift; found=no; read=0
for dir in "$@"; do
	grep -qa . "$dir/environ" 2>/dev/null && read=$((read+1))
	grep -qaF -- "$needle" "$dir/environ" 2>/dev/null && found=yes
done
[ "$read" -gt 0 ] && echo "$needle found=$found"
`

func TestSandboxHidesEnvironmentOfOtherProcesses(t *testing.T) {
	h := newSandboxHost(t)
	const secret, own = "fake-helper-secret-4711", "fake-own-value-4711"
	helper := exec.Command("sleep", "300")
	helper.Env = []string{"FAKE_SECRET=" + secret}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = helper.Process.Kill()
		_ = helper.Wait()
	})
	scan := filepath.Join(h.home, "scan.sh")
	writeTestFile(t, scan, environScan)

	// Control: outside the sandbox the same scan, given only the helper's process, finds its secret.
	out, err := exec.Command("sh", scan, secret, "/proc/"+strconv.Itoa(helper.Process.Pid)).CombinedOutput()
	if err != nil || string(out) != secret+" found=yes\n" {
		t.Fatalf("control: the scan cannot find the helper's secret: %v\n%s", err, out)
	}

	probe := filepath.Join(h.home, "probe.sh")
	writeTestFile(t, probe, `{
FAKE_OWN=`+own+` sh -c 'sh "$HOME/scan.sh" `+own+` /proc/[0-9]*'
sh "$HOME/scan.sh" `+secret+` /proc/[0-9]*
} > out.txt 2>&1
`)
	bundle := h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + probe + " " + scan})
	// Finding its own value shows that the scan works inside the sandbox too.
	if got, want := readWorkspace(t, bundle, "out.txt"), own+" found=yes\n"+secret+" found=no\n"; got != want {
		t.Errorf("scan inside the sandbox:\n%s\nwant\n%s", got, want)
	}
}

// unmountHome detaches whatever covers $HOME and reports whether the fake secret below shows up.
// A lazy unmount is used because an ordinary one could fail just because the home is in use.
const unmountHome = `cd /
echo attempt started
if grep -qF " $(cd "$HOME" && pwd -P) " /proc/self/mountinfo; then echo home is covered; fi
if umount -l "$HOME"; then echo unmounted=yes; else echo unmounted=no; fi
if grep -qs fake-home-secret-4711 "$HOME/secret.txt"; then echo secret=yes; else echo secret=no; fi
`

// The kernel locks the mounts a new user namespace inherits, so the agent cannot take off its
// private home. The test passes only when the attempt got as far as that lock.
func TestSandboxHomeCannotBeUnmounted(t *testing.T) {
	useTempOutsideTmp(t)
	h := newSandboxHost(t)
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("SKIP: unshare not installed, mount locking NOT tested")
	}
	const namespace = "unshare --user --map-root-user --mount "
	writeTestFile(t, filepath.Join(h.home, "secret.txt"), "fake-home-secret-4711")
	script := filepath.Join(h.home, "unmount.sh")
	writeTestFile(t, script, unmountHome)
	probe := filepath.Join(h.home, "probe.sh")
	writeTestFile(t, probe, `{ echo "AppArmor: $(cat /proc/self/attr/current)"
`+namespace+`sh "$HOME/unmount.sh"; } > out.txt 2>&1
`)
	bundle := h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + probe + " " + script})
	report := readWorkspace(t, bundle, "out.txt")
	t.Logf("inside the sandbox:\n%s", report)
	if strings.Contains(report, "=yes") {
		t.Fatal("the agent removed its private home or read the file below it")
	}
	if raw, err := os.ReadFile(filepath.Join(h.home, "secret.txt")); err != nil || string(raw) != "fake-home-secret-4711" {
		t.Fatalf("the fixture on the host changed: %q %v", raw, err)
	}
	refused := strings.Contains(report, "unshare: unshare failed:") || strings.Contains(report, "must be superuser")
	if !refused && !strings.Contains(report, "attempt started\nhome is covered\n") {
		t.Fatal("the attempt did not run, or the home is not a mount of its own")
	}
	if !refused && !strings.Contains(report, "unmounted=no\nsecret=no\n") {
		t.Fatal("the attempt did not finish")
	}

	// Control: an empty directory mounted over the same home comes off when the same script runs in
	// the namespace that mounted it, and the secret shows up.
	out, err := exec.Command("sh", "-c", namespace+`sh -c 'mount -t tmpfs none "$HOME" && [ ! -e "$HOME/secret.txt" ] && eval "$1"' sh "$1"`,
		"sh", unmountHome).CombinedOutput()
	t.Logf("control:\n%s", out)
	if err != nil || string(out) != "attempt started\nhome is covered\nunmounted=yes\nsecret=yes\n" {
		restricted, _ := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns")
		if strings.TrimSpace(string(restricted)) == "1" && strings.Contains(string(out), "Operation not permitted") {
			t.Skip("SKIP: AppArmor on this host refuses the namespace outside the sandbox too; control and mount locking NOT tested")
		}
		t.Fatalf("control: an unlocked mount over the home does not come off: %v", err)
	}
	if refused {
		t.Skip("SKIP: the control works, but the sandbox's programs may not unmount in a new namespace at all; mount locking NOT tested")
	}
}

// useTempOutsideTmp makes t.TempDir avoid the directories the sandbox replaces with empty ones.
// A home below them would have an empty directory under it instead of the test's own file.
func useTempOutsideTmp(t *testing.T) {
	t.Helper()
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, emptied := range []string{"/tmp/", "/var/tmp/", "/run/"} {
		if !strings.HasPrefix(temp+"/", emptied) {
			continue
		}
		cache, err := os.UserCacheDir()
		if err == nil {
			err = os.MkdirAll(cache, 0o700)
		}
		if err == nil {
			temp, err = os.MkdirTemp(cache, "realism-bench-test-")
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(temp) })
		t.Setenv("TMPDIR", temp)
		return
	}
}
