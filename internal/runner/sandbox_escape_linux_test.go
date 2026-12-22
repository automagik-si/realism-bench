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
if umount -l "$HOME"; then echo unmounted=yes; else echo unmounted=no; fi
if grep -qs fake-home-secret-4711 "$HOME/secret.txt"; then echo secret=yes; else echo secret=no; fi
`

func TestSandboxHomeCannotBeUnmounted(t *testing.T) {
	h := newSandboxHost(t)
	if _, err := exec.LookPath("unshare"); err != nil {
		t.Skip("SKIP: unshare not installed, unmounting the private home NOT tested")
	}
	writeTestFile(t, filepath.Join(h.home, "secret.txt"), "fake-home-secret-4711")
	script := filepath.Join(h.home, "unmount.sh")
	writeTestFile(t, script, unmountHome)

	probe := filepath.Join(h.home, "probe.sh")
	writeTestFile(t, probe, `{ unshare --user --map-root-user --mount sh "$HOME/unmount.sh" || echo namespace refused; } > out.txt 2>&1
`)
	bundle := h.run(t, RunRequest{Harness: "custom", CustomCmd: "sh " + probe + " " + script})
	report := readWorkspace(t, bundle, "out.txt")
	t.Logf("inside the sandbox:\n%s", report)
	if strings.Contains(report, "=yes") {
		t.Error("the agent removed its private home or read the file below it")
	}
	if !strings.Contains(report, "unmounted=no\nsecret=no\n") && !strings.Contains(report, "namespace refused") {
		t.Error("the attempt did not run")
	}
	if raw, err := os.ReadFile(filepath.Join(h.home, "secret.txt")); err != nil || string(raw) != "fake-home-secret-4711" {
		t.Errorf("the fixture on the host changed: %q %v", raw, err)
	}

	real, err := filepath.EvalSymlinks(h.home)
	if err != nil {
		t.Fatal(err)
	}
	// Control: an empty directory mounted over the same home comes off when the same script runs in
	// the namespace that mounted it, and the secret shows up.
	out, err := exec.Command("bwrap", "--unshare-user", "--uid", "0", "--gid", "0", "--cap-add", "CAP_SYS_ADMIN",
		"--die-with-parent", "--ro-bind", "/", "/", "--tmpfs", real, "sh", "-c", unmountHome).CombinedOutput()
	if raw, _ := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); strings.TrimSpace(string(raw)) == "1" {
		t.Skipf("SKIP: the escape failed, but AppArmor blocks every unprivileged unmount on this host, so the control NOT tested:\n%s", out)
	}
	if err != nil || string(out) != "unmounted=yes\nsecret=yes\n" {
		t.Fatalf("control: an unlocked mount over the home does not come off: %v\n%s", err, out)
	}
}
