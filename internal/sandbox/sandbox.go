// Package sandbox wraps a benchmark agent launch in bubblewrap so the agent cannot read other
// runs, judge rubrics or the user's submit token. See docs/rfc-agent-run-sandbox.md.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Mode selects whether the agent is sandboxed.
type Mode string

const (
	Auto Mode = "auto" // sandbox on Linux, refusing to run when it cannot; warn elsewhere
	On   Mode = "on"   // sandbox or refuse, on every platform
	Off  Mode = "off"  // never sandbox
)

const (
	ModeEnv = "REALISM_BENCH_SANDBOX"
	BindEnv = "REALISM_BENCH_SANDBOX_BIND"
)

// ParseMode parses a --sandbox value; an empty value falls back to $REALISM_BENCH_SANDBOX, then auto.
func ParseMode(s string) (Mode, error) {
	if s = strings.ToLower(strings.TrimSpace(s)); s == "" {
		s = strings.ToLower(strings.TrimSpace(os.Getenv(ModeEnv)))
	}
	switch Mode(s) {
	case "":
		return Auto, nil
	case Auto, On, Off:
		return Mode(s), nil
	}
	return "", fmt.Errorf("invalid sandbox mode %q (use auto, on or off)", s)
}

// Resolve reports whether a run in this mode is sandboxed. It fails, rather than falling back,
// when the mode asks for a sandbox that does not work on this host.
func Resolve(mode Mode) (bool, error) {
	if mode == Off || (mode == Auto && runtime.GOOS != "linux") {
		return false, nil
	}
	if err := Available(); err != nil {
		return false, fmt.Errorf("agent sandbox unavailable: %w\n"+
			"Install bubblewrap and allow unprivileged user namespaces, or accept that the agent can read "+
			"other runs, judge rubrics and your submit token with --sandbox=off (%s=off)", err, ModeEnv)
	}
	return true, nil
}

// Available launches a trivial sandbox, because an installed bwrap may still be blocked by the kernel.
func Available() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("bubblewrap needs Linux, this is %s", runtime.GOOS)
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return errors.New("bwrap not found on PATH")
	}
	return probe(append([]string{bwrap}, append(baseArgs(), "--tmpfs", "/tmp")...))
}

// probe runs `true` under the given bwrap command line.
func probe(bwrapArgv []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args := append(append([]string{}, bwrapArgv[1:]...), "--", "true")
	if out, err := exec.CommandContext(ctx, bwrapArgv[0], args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// baseArgs is the read-only view of the host with fresh /proc and /dev and private namespaces.
// The network is shared on purpose: the model API, npm and the loopback preview server need it.
func baseArgs() []string {
	return []string{
		"--unshare-user-try", "--unshare-pid", "--unshare-ipc", "--die-with-parent",
		"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev",
	}
}

// Bind is an extra host path the user chose to expose.
type Bind struct {
	Path     string
	Writable bool
}

// ParseBinds parses a --sandbox-bind value: comma-separated absolute or ~/ paths, each
// optionally ending in :rw. An empty value falls back to $REALISM_BENCH_SANDBOX_BIND.
func ParseBinds(s, home string) ([]Bind, error) {
	if strings.TrimSpace(s) == "" {
		s = os.Getenv(BindEnv)
	}
	var out []Bind
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		p, rw := strings.CutSuffix(item, ":rw")
		p = expandHome(p, home)
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("sandbox bind %q must be an absolute or ~/ path", item)
		}
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("sandbox bind: %w", err)
		}
		out = append(out, Bind{Path: filepath.Clean(p), Writable: rw})
	}
	return out, nil
}

func expandHome(p, home string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(home, rest)
	}
	return p
}

// Request describes one agent launch.
type Request struct {
	StoreRoot string
	WorkDir   string // the only part of the run the agent sees
	Harness   string
	Profile   string
	CustomCmd string
	Binary    string   // argv[0] of the harness
	CLIPath   string   // realism-bench path given to the agent; served as a rubric-free copy
	TasksDir  string   // on-disk tasks/ in use, if any; hidden with the checkout around it
	QwenDirs  []string // resolved Qwen runtime directories
	Binds     []Bind
}

// Sandbox is a prepared launch. Finish must be called once the agent has exited.
type Sandbox struct {
	argv     []string
	private  string
	sessions []sessionDir
	env      []string
}

// sessionDir is a harness log directory the agent sees empty; Finish copies what it wrote to host.
// host is pinned before the launch: the agent can write the harness's state directory, so it could
// later swap a parent of the log directory for a symlink.
type sessionDir struct {
	private string
	host    *os.Root
}

// Wrap returns the bwrap command line that runs argv inside the sandbox.
func (s *Sandbox) Wrap(argv []string) []string {
	return append(append(append([]string{}, s.argv...), "--"), argv...)
}

// Env returns the variables the agent needs on top of its normal environment.
func (s *Sandbox) Env() []string { return s.env }

type mount struct {
	kind, src, dst string // kind is a bwrap flag; src is empty for --tmpfs
}

type planner struct {
	req     Request
	workDir string // real path
	home    string // real path
	rawHome string // $HOME as set
	private string
	hidden  []string // real roots replaced by an empty directory
	secrets []string // real paths that no bind may expose
	binds   map[string]mount
	masks   map[string]mount
	files   int
	out     *Sandbox
}

// Prepare builds the mount plan and checks that bwrap accepts it.
func Prepare(req Request) (*Sandbox, error) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, errors.New("bwrap not found on PATH")
	}
	p, err := buildPlan(req)
	if err != nil {
		return nil, err
	}
	p.out.argv = append([]string{bwrap}, p.args()...)
	if err := probe(p.out.argv); err != nil {
		p.out.discard()
		return nil, fmt.Errorf("start agent sandbox: %w", err)
	}
	return p.out, nil
}

// buildPlan decides every mount and creates the run's private directories under
// <store>/.sandbox. It does not need bwrap.
func buildPlan(req Request) (_ *planner, err error) {
	rawHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	home, err := filepath.EvalSymlinks(rawHome)
	if err != nil {
		return nil, err
	}
	if home == "/" {
		return nil, errors.New("the home directory is /, which cannot be hidden")
	}
	workDir, err := filepath.EvalSymlinks(req.WorkDir)
	if err != nil {
		return nil, err
	}
	parent := filepath.Join(req.StoreRoot, ".sandbox")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	private, err := os.MkdirTemp(parent, "run-")
	if err != nil {
		return nil, err
	}
	// Everything below reads real paths, so symlinked stores and homes cannot slip past a mask.
	if private, err = filepath.EvalSymlinks(private); err != nil {
		return nil, err
	}
	s := &Sandbox{private: private, env: []string{"TMPDIR=/tmp"}}
	defer func() {
		if err != nil {
			s.discard()
		}
	}()
	p := &planner{
		req: req, workDir: workDir, home: home, rawHome: filepath.Clean(rawHome), private: private, out: s,
		hidden: []string{home, "/tmp", "/var/tmp", "/run"},
		binds:  map[string]mount{}, masks: map[string]mount{},
	}
	for _, dir := range []string{req.StoreRoot, filepath.Join(home, ".lmark"), req.TasksDir} {
		if real, rerr := filepath.EvalSymlinks(dir); rerr == nil && dir != "" {
			p.secrets = append(p.secrets, real)
			// The checkout's Git objects hold the rubrics too.
			if root := filepath.Dir(real); dir == req.TasksDir && !within(home, root) {
				if _, gerr := os.Lstat(filepath.Join(root, ".git")); gerr == nil {
					p.secrets = append(p.secrets, root)
				}
			}
		}
	}
	privHome := filepath.Join(private, "home")
	if err := os.Mkdir(privHome, 0o700); err != nil {
		return nil, err
	}

	if err := p.addTools(); err != nil {
		return nil, err
	}
	if err := p.addHarnessState(); err != nil {
		return nil, err
	}
	for _, b := range req.Binds {
		real, rerr := filepath.EvalSymlinks(b.Path)
		if rerr != nil {
			return nil, rerr
		}
		if within(home, real) {
			return nil, fmt.Errorf("sandbox bind %s would expose the whole home directory", b.Path)
		}
		masked := p.isSecret(real)
		for dst := range p.masks {
			masked = masked || within(real, dst)
		}
		if masked {
			return nil, fmt.Errorf("sandbox bind %s is hidden from agents (runs, rubrics, old logs or personal configuration) and cannot be exposed", b.Path)
		}
		p.bind(b.Path, b.Writable)
	}
	for _, dir := range p.secrets {
		if p.visible(dir) {
			p.mask(mount{"--tmpfs", "", dir})
		}
	}
	return p, p.addCLI()
}

// args returns the plan as bwrap arguments.
func (p *planner) args() []string {
	argv := baseArgs()
	for _, pattern := range []string{"/dev/dri", "/dev/nvidia*", "/dev/kfd", "/dev/dxg"} {
		nodes, _ := filepath.Glob(pattern)
		for _, n := range nodes {
			argv = append(argv, "--dev-bind-try", n, n)
		}
	}
	argv = append(argv, "--tmpfs", "/tmp", "--tmpfs", "/var/tmp", "--tmpfs", "/run")
	// DNS configuration and driver paths; every control socket under /run stays hidden.
	for _, dir := range []string{"/run/systemd/resolve", "/run/NetworkManager/resolv.conf", "/run/resolvconf", "/run/nscd", "/run/opengl-driver", "/run/current-system"} {
		argv = append(argv, "--ro-bind-try", dir, dir)
	}
	argv = append(argv, "--perms", "0700", "--dir", fmt.Sprintf("/run/user/%d", os.Getuid()))
	// Container-engine sockets kept outside /run give root on the host.
	for _, dir := range []string{"/var/lib/incus", "/var/lib/lxd", "/var/snap/lxd/common/lxd"} {
		if st, serr := os.Stat(dir); serr == nil && st.IsDir() {
			argv = append(argv, "--tmpfs", dir)
		}
	}
	argv = append(argv, "--bind", filepath.Join(p.private, "home"), p.home)
	if p.rawHome != p.home && p.isHidden(p.rawHome) {
		// $HOME is reached through a symlink that the empty directories above just hid.
		argv = append(argv, "--symlink", p.home, p.rawHome)
	}
	argv = appendMounts(argv, p.binds)
	argv = appendMounts(argv, p.masks)
	argv = append(argv, "--bind", p.workDir, p.workDir)
	if lex := p.lexical(p.req.WorkDir); lex != p.workDir && !p.visible(lex) {
		argv = append(argv, "--symlink", p.workDir, lex) // a second mount would change the agent's real cwd
	}
	return append(argv, "--chdir", p.req.WorkDir)
}

// appendMounts emits mounts parents first, so a nested mount is never covered by its parent.
func appendMounts(argv []string, m map[string]mount) []string {
	list := make([]mount, 0, len(m))
	for _, mt := range m {
		list = append(list, mt)
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i].dst) != len(list[j].dst) {
			return len(list[i].dst) < len(list[j].dst)
		}
		return list[i].dst < list[j].dst
	})
	for _, mt := range list {
		argv = append(argv, mt.kind)
		if mt.src != "" {
			argv = append(argv, mt.src)
		}
		argv = append(argv, mt.dst)
	}
	return argv
}

// within reports whether path is root or lies below it.
func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

func (p *planner) isHidden(path string) bool {
	for _, root := range p.hidden {
		if within(path, root) {
			return true
		}
	}
	return false
}

func (p *planner) isSecret(path string) bool {
	for _, s := range p.secrets {
		if within(path, s) {
			return true
		}
	}
	return false
}

// visible reports whether the agent could reach a real path through the mounts planned so far.
func (p *planner) visible(path string) bool {
	if !p.isHidden(path) {
		return true
	}
	for dst := range p.binds {
		if within(path, dst) {
			return true
		}
	}
	return false
}

// lexical rewrites a path below $HOME to the real home directory, leaving later symlinks alone.
func (p *planner) lexical(path string) string {
	path = filepath.Clean(path)
	if within(path, p.rawHome) {
		return p.home + strings.TrimPrefix(path, p.rawHome)
	}
	return path
}

// bind exposes an existing host path at its real location. Missing and secret paths are skipped.
func (p *planner) bind(path string, writable bool) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || within(p.home, real) || p.isSecret(real) {
		return
	}
	if writable {
		p.addBind(mount{"--bind", real, real})
	} else if !p.visible(real) {
		p.addBind(mount{"--ro-bind", real, real})
	}
	p.link(path, real)
}

// link recreates the hidden symlinks between path and real. Mounting the target there instead
// would let it escape the masks, which cover real paths only.
func (p *planner) link(path, real string) {
	for i := 0; i < 16; i++ {
		if lex := p.lexical(path); lex != real && !p.visible(lex) {
			p.addBind(mount{"--symlink", real, lex})
		}
		target, err := os.Readlink(path)
		if err != nil {
			return
		}
		if !filepath.IsAbs(target) {
			dir, err := filepath.EvalSymlinks(filepath.Dir(path))
			if err != nil {
				return
			}
			target = filepath.Join(dir, target)
		}
		path = target
	}
}

func (p *planner) addBind(m mount) {
	for dst, old := range p.binds {
		if within(dst, m.dst) && (old.kind == "--symlink" || (m.kind == "--bind" && old.kind == "--ro-bind")) {
			delete(p.binds, dst) // it would clash with, or cover part of, the new directory
		}
	}
	p.binds[m.dst] = m
}

func (p *planner) mask(m mount) { p.masks[m.dst] = m }

// maskFile hides a file or socket behind an empty private file. An empty file is also a valid
// empty SQLite database.
func (p *planner) maskFile(path string) error { return p.replaceFile(path, nil) }

// replaceFile puts a private file with the given content over path; the agent's edits to it are
// discarded.
func (p *planner) replaceFile(path string, content []byte) error {
	p.files++
	file := filepath.Join(p.private, fmt.Sprintf("file-%d", p.files))
	if err := os.WriteFile(file, content, 0o600); err != nil {
		return err
	}
	p.mask(mount{"--bind", file, path})
	return nil
}

// addTools exposes PATH directories and the installations of the programs a run needs when they
// live in a hidden directory.
func (p *planner) addTools() error {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			p.bind(dir, false)
		}
	}
	tools := []string{p.req.Binary, "node", "npm", "npx", "bun", "git", "python3", "ffmpeg"}
	chromes := []string{os.Getenv("REALISM_BENCH_CHROME"), os.Getenv("LMARK_CHROME"), "google-chrome", "chromium", "chromium-browser"}
	if p.req.CustomCmd != "" {
		for _, word := range commandWords(p.req.CustomCmd) {
			tools = append(tools, expandHome(word, p.rawHome))
		}
	}
	for _, t := range tools {
		p.addTool(t, false)
	}
	for _, c := range chromes {
		p.addTool(c, true)
	}
	return nil
}

func (p *planner) addTool(name string, wholeDir bool) {
	if name == "" {
		return
	}
	path, err := exec.LookPath(name)
	if err != nil {
		// A script passed to an interpreter in a custom command need not be executable.
		if st, serr := os.Stat(name); serr != nil || !filepath.IsAbs(name) || !st.Mode().IsRegular() {
			return
		}
		path = name
	}
	if path, err = filepath.Abs(path); err != nil {
		return
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return
	}
	if p.isHidden(real) {
		for _, dir := range p.installPaths(real, wholeDir) {
			p.bind(dir, false)
		}
	}
	p.bind(path, false)
}

// installPaths picks the least a program is likely to need: its node_modules tree, its bin and
// library directories, or just the file. The prefix itself stays hidden: tool homes such as
// ~/.cargo and ~/go also hold credentials and downloaded sources.
func (p *planner) installPaths(real string, wholeDir bool) []string {
	if i := strings.Index(real, "/node_modules/"); i >= 0 {
		return []string{real[:i+len("/node_modules")]}
	}
	dir := filepath.Dir(real)
	if filepath.Base(dir) == "bin" {
		prefix, paths := filepath.Dir(dir), []string{dir}
		_, gitErr := os.Lstat(filepath.Join(prefix, ".git"))
		if gitErr != nil && !within(p.home, prefix) && prefix != filepath.Join(p.home, ".local") {
			for _, lib := range []string{"lib", "lib64", "libexec", "pyvenv.cfg"} {
				paths = append(paths, filepath.Join(prefix, lib))
			}
		}
		return paths
	}
	if wholeDir && !within(p.home, dir) {
		return []string{dir}
	}
	return []string{real}
}

// addHarnessState exposes the harness's own login and state, with old session logs and daemon
// sockets hidden.
func (p *planner) addHarnessState() error {
	for _, st := range harnessStates(p.req, p.rawHome) {
		for i, dir := range st.dirs {
			if i == 0 {
				// The harness would create it on first use; it has to exist to be shared.
				if err := os.MkdirAll(dir, 0o700); err != nil {
					return err
				}
			}
			p.bind(dir, true)
		}
		for _, c := range st.copies {
			raw, err := c.read()
			if err != nil {
				return err
			}
			if raw == nil {
				continue
			}
			lex := p.lexical(c.path)
			if err := os.WriteFile(filepath.Join(p.private, "home", strings.TrimPrefix(lex, p.home)), raw, 0o600); err != nil {
				return err
			}
			// No bind may bring the original back, here or where a symlink leads.
			p.secrets = append(p.secrets, lex)
			if real, err := filepath.EvalSymlinks(c.path); err != nil {
				return err
			} else if real != lex {
				if err := p.replaceFile(real, raw); err != nil {
					return err
				}
			}
		}
		for _, c := range st.configs {
			real, err := filepath.EvalSymlinks(c.path)
			if err != nil {
				continue
			}
			p.link(c.path, real)
			raw, err := c.read()
			if err != nil {
				return err
			}
			if err := p.replaceFile(real, raw); err != nil {
				return err
			}
		}
		for _, dir := range st.sessions {
			if err := p.addSessions(dir); err != nil {
				return err
			}
		}
		for _, pattern := range st.hidden {
			matches, _ := filepath.Glob(pattern)
			for _, m := range matches {
				// Mask a hidden target too: a later bind could bring it back.
				real, err := filepath.EvalSymlinks(m)
				if err != nil || within(p.home, real) {
					continue
				}
				if _, done := p.masks[real]; done {
					continue
				}
				if fi, serr := os.Stat(real); serr == nil && fi.IsDir() {
					p.mask(mount{"--tmpfs", "", real})
				} else if err := p.maskFile(real); err != nil {
					return err
				}
			}
		}
		for _, dir := range st.dirs {
			if err := p.maskSockets(dir); err != nil {
				return err
			}
		}
		for _, name := range st.mkdirs {
			if err := os.MkdirAll(filepath.Join(p.private, "home", name), 0o700); err != nil {
				return err
			}
		}
		p.out.env = append(p.out.env, st.env...)
	}
	return nil
}

// addSessions gives the agent an empty log directory in place of dir.
func (p *planner) addSessions(dir string) error {
	if _, err := os.Stat(filepath.Dir(dir)); err != nil {
		return nil // that variant of the harness has never run here
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if within(p.home, real) {
		return fmt.Errorf("session directory %s contains the home directory", dir)
	}
	p.link(dir, real)
	if _, done := p.masks[real]; done {
		return nil
	}
	priv := filepath.Join(p.private, fmt.Sprintf("sessions-%d", len(p.out.sessions)))
	if err := os.Mkdir(priv, 0o700); err != nil {
		return err
	}
	host, err := os.OpenRoot(real)
	if err != nil {
		return err
	}
	p.mask(mount{"--bind", priv, real})
	p.out.sessions = append(p.out.sessions, sessionDir{private: priv, host: host})
	return nil
}

// maskSockets hides Unix sockets near the top of a state directory: a harness daemon listening
// there runs outside the sandbox and could act for the agent.
func (p *planner) maskSockets(dir string) error {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_, masked := p.masks[path]
			if masked || strings.Count(strings.TrimPrefix(path, root), "/") > 3 || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSocket != 0 {
			return p.maskFile(path)
		}
		return nil
	})
}

// cliNames match every published name of this program and its npm packages.
var cliNames = []string{"realism-bench*", "lmark*", "@automagik/lmark*", "@automagik/realism-bench*"}

// addCLI serves a rubric-free copy of this binary at CLIPath and over every other visible copy.
func (p *planner) addCLI() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	clean := filepath.Join(p.private, "realism-bench")
	if err := writeRubricFreeCopy(exe, clean); err != nil {
		return err
	}
	serve := func(path string) {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			p.mask(mount{"--ro-bind", clean, real})
			p.link(path, real)
		}
	}
	modules := map[string]bool{"/usr/lib/node_modules": true, "/usr/local/lib/node_modules": true}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	for dst := range p.binds {
		dirs = append(dirs, dst)
		if filepath.Base(dst) == "node_modules" {
			modules[dst] = true
		}
		modules[filepath.Join(dst, "node_modules")] = true
		modules[filepath.Join(dst, "lib", "node_modules")] = true
	}
	copies := []string{exe}
	for _, dir := range dirs {
		for _, pattern := range cliNames[:2] {
			found, _ := filepath.Glob(filepath.Join(dir, pattern))
			copies = append(copies, found...)
		}
	}
	for _, c := range copies {
		real, err := filepath.EvalSymlinks(c)
		if err != nil || !p.visible(real) {
			continue
		}
		if i := strings.Index(real, "/node_modules/"); i >= 0 {
			modules[real[:i+len("/node_modules")]] = true
			continue
		}
		if fi, err := os.Stat(real); err == nil && fi.Mode().IsRegular() {
			serve(real)
		}
	}
	for dir := range modules {
		for _, pattern := range cliNames {
			found, _ := filepath.Glob(filepath.Join(dir, pattern))
			for _, pkg := range found {
				if real, err := filepath.EvalSymlinks(pkg); err == nil && p.visible(real) {
					if fi, err := os.Stat(real); err == nil && fi.IsDir() {
						p.mask(mount{"--tmpfs", "", real})
					}
				}
			}
		}
	}
	if p.req.CLIPath != "" {
		serve(p.req.CLIPath)
	}
	return nil
}
