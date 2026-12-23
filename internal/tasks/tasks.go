// Package tasks loads built-in and on-disk Realism-Bench v1.0 / v2.0 task definitions and starter templates.
package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	builtintasks "github.com/automagik-si/realism-bench/v2/tasks"
)

const (
	DefaultSuiteVersion = "1.0"
	SuiteVersionV1      = "1.0"
	SuiteVersionV2      = "2.0"

	maxStarterFileBytes = 4 << 20 // 4 MiB cap for starter template reads
	MaxGitFileBytes     = 8192    // 8 KiB cap for root .git gitfile metadata
)

// ErrFIFO is wrapped by bounded regular-file readers when a target path resolves to a named pipe
// (FIFO) so callers can refuse to launch external child processes that would block opening it.
var ErrFIFO = errors.New("named pipe (FIFO)")

// NormalizeSuiteVersion canonicalizes user-provided suite version strings ("1", "v1.0", "2", "v2.0")
// into "1.0" or "2.0".
func NormalizeSuiteVersion(v string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return SuiteVersionV1, nil
	}
	s = strings.TrimPrefix(s, "v")
	switch s {
	case "1", "1.0":
		return SuiteVersionV1, nil
	case "2", "2.0":
		return SuiteVersionV2, nil
	default:
		return "", fmt.Errorf("unsupported suite version %q (supported: 1.0, 2.0)", v)
	}
}

type VideoSpec struct {
	Mode      string `json:"mode"`       // "bench" or "walkthrough"
	Query     string `json:"query"`      // e.g. "?bench=1&seed=42"
	DurationS int    `json:"duration_s"` // target capture seconds
	FPS       int    `json:"fps"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type CaptureSpec struct {
	Width  int `json:"width"`
	Height int `json:"height"`
	FPS    int `json:"fps"`
}

type CounterfactualSpec struct {
	Control   string  `json:"control"`
	FlipTimeS float64 `json:"flip_time_s"`
	OnValue   float64 `json:"on_value"`
	OffValue  float64 `json:"off_value"`
}

type BriefItem struct {
	ID       string  `json:"id"`
	T        float64 `json:"t"`
	Question string  `json:"question"`
}

type SceneSpec struct {
	Tier           string              `json:"tier"` // "anchored" | "cinema" | "holdout"
	DurationS      float64             `json:"duration_s"`
	Capture        CaptureSpec         `json:"capture"`
	Rail           string              `json:"rail"`
	CheckpointsS   []float64           `json:"checkpoints_s"`
	ArenaSegmentsS [][2]float64        `json:"arena_segments_s"`
	FPSWindowsS    [][2]float64        `json:"fps_windows_s"`
	ZeroAsset      bool                `json:"zero_asset"`
	Counterfactual *CounterfactualSpec `json:"counterfactual,omitempty"`
	Checklist      []BriefItem         `json:"brief_checklist,omitempty"`
}

type Task struct {
	ID              string     `json:"id"`
	Title           string     `json:"title"`
	Kind            string     `json:"kind"` // "scene" | "app" | "game" | "custom"
	SuiteVersion    string     `json:"suite_version,omitempty"`
	TaskVersion     string     `json:"task_version,omitempty"`
	ProtocolVersion string     `json:"protocol_version,omitempty"`
	Summary         string     `json:"summary"`
	PromptFile      string     `json:"prompt_file"`
	RubricFile      string     `json:"rubric_file"`
	StarterDir      string     `json:"starter_dir,omitempty"`
	Video           VideoSpec  `json:"video"`
	StepQuery       string     `json:"step_query,omitempty"`
	Scene           *SceneSpec `json:"scene,omitempty"`

	Dir       string `json:"-"`
	Prompt    string `json:"-"`
	Rubric    string `json:"-"`
	RailBytes []byte `json:"-"`
}

// ArenaSegmentSeconds is the length of the segment seg_<n>.mp4 that the evaluator cuts from the film.
func (t Task) ArenaSegmentSeconds(name string) (seconds float64, ok bool) {
	if t.Scene == nil {
		return 0, false
	}
	segments := t.Scene.ArenaSegmentsS
	if len(segments) == 0 {
		segments = [][2]float64{{0, t.Scene.DurationS}}
	}
	for i, seg := range segments {
		if name == fmt.Sprintf("seg_%d.mp4", i) {
			seconds = min(seg[1], t.Scene.DurationS) - seg[0]
			return seconds, seconds > 0
		}
	}
	return 0, false
}

func (t Task) IsScene() bool {
	return t.Kind == "scene" && t.Scene != nil
}

// FindTasksDir locates the tasks/ directory from REALISM_BENCH_TASKS_DIR, LMARK_TASKS_DIR, cwd, or executable parent.
func FindTasksDir() string {
	for _, env := range []string{"REALISM_BENCH_TASKS_DIR", "LMARK_TASKS_DIR"} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			if st, err := os.Stat(v); err == nil && st.IsDir() {
				abs, _ := filepath.Abs(v)
				return abs
			}
		}
	}
	cands := []string{"tasks"}
	if exe, err := os.Executable(); err == nil {
		d := filepath.Dir(exe)
		cands = append(cands, filepath.Join(d, "tasks"), filepath.Join(d, "..", "tasks"))
	}
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for i := 0; i < 4; i++ {
			cands = append(cands, filepath.Join(cur, "tasks"))
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	for _, c := range cands {
		if hasTaskDefs(c) {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	return ""
}

func hasTaskDefs(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "task.json")); err == nil {
			return true
		}
	}
	return false
}

func List() ([]Task, error) {
	return ListForSuite(DefaultSuiteVersion)
}

func ListForSuite(suiteVersion string) ([]Task, error) {
	suite, err := NormalizeSuiteVersion(suiteVersion)
	if err != nil {
		return nil, err
	}
	seen := map[string]Task{}
	if dir := FindTasksDir(); dir != "" {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
					continue
				}
				if t, err := loadFromDir(filepath.Join(dir, e.Name()), suite); err == nil {
					seen[t.ID] = t
				}
			}
		}
	}
	if bFS := builtintasks.BuiltinFS(); bFS != nil {
		if entries, err := fs.ReadDir(bFS, "."); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), "_") {
					continue
				}
				if t, err := loadFromFS(bFS, e.Name(), suite); err == nil {
					if _, exists := seen[t.ID]; !exists {
						seen[t.ID] = t
					}
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no benchmark tasks found (set REALISM_BENCH_TASKS_DIR or run via npx realism-bench)")
	}
	out := make([]Task, 0, len(seen))
	for _, t := range seen {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := taskSortRank(out[i]), taskSortRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func taskSortRank(t Task) int {
	if t.Scene != nil {
		switch t.Scene.Tier {
		case "anchored":
			return 0
		case "cinema":
			return 1
		case "holdout":
			return 2
		}
	}
	return 3
}

func Load(idOrPromptPath string) (Task, error) {
	return LoadForSuite(idOrPromptPath, DefaultSuiteVersion)
}

func LoadForSuite(idOrPromptPath, suiteVersion string) (Task, error) {
	suite, err := NormalizeSuiteVersion(suiteVersion)
	if err != nil {
		return Task{}, err
	}
	if st, err := os.Stat(idOrPromptPath); err == nil && !st.IsDir() {
		raw, err := os.ReadFile(idOrPromptPath)
		if err != nil {
			return Task{}, err
		}
		base := strings.TrimSuffix(filepath.Base(idOrPromptPath), filepath.Ext(idOrPromptPath))
		return Task{
			ID:              sanitizeID(base),
			Title:           base,
			Kind:            "custom",
			SuiteVersion:    suite,
			TaskVersion:     suite,
			ProtocolVersion: suite,
			Summary:         "Custom prompt from " + idOrPromptPath,
			Prompt:          string(raw),
			Rubric:          defaultCustomRubric,
			Video:           VideoSpec{Mode: "walkthrough", DurationS: 12, FPS: 20, Width: 1280, Height: 720},
		}, nil
	}
	if dir := FindTasksDir(); dir != "" {
		if t, err := loadFromDir(filepath.Join(dir, idOrPromptPath), suite); err == nil {
			return t, nil
		}
	}
	if bFS := builtintasks.BuiltinFS(); bFS != nil {
		if t, err := loadFromFS(bFS, idOrPromptPath, suite); err == nil {
			return t, nil
		}
	}
	return Task{}, fmt.Errorf("task %q not found (set REALISM_BENCH_TASKS_DIR or pass a .md prompt path)", idOrPromptPath)
}

// CopyStarter stages the task's starter template (and rail.json for scenes) into workDir.
// Works both from an on-disk tasks/ directory and from the embedded BuiltinFS.
func (t Task) CopyStarter(workDir string) error {
	if t.StarterDir != "" {
		copied := false
		src, hasDisk, err := t.DiskStarterDir()
		if err != nil {
			return fmt.Errorf("copy starter from disk: %w", err)
		}
		if hasDisk {
			if err := copyDiskTree(src, workDir); err != nil {
				return fmt.Errorf("copy starter from disk: %w", err)
			}
			copied = true
		}
		if !copied {
			embSub := strings.TrimPrefix(path.Clean(path.Join(t.ID, t.StarterDir)), "/")
			if bFS := builtintasks.BuiltinFS(); bFS != nil {
				if sub, err := fs.Sub(bFS, embSub); err == nil {
					if err := copyEmbeddedTree(sub, workDir); err != nil {
						return fmt.Errorf("copy embedded starter %s: %w", embSub, err)
					}
					copied = true
				}
			}
		}
		if !copied {
			return fmt.Errorf("task %q requires starter assets (%s) — run via `npx realism-bench` or set REALISM_BENCH_TASKS_DIR", t.ID, t.StarterDir)
		}
	}
	// Overlay the task's canonical rail.json into the workspace root
	if len(t.RailBytes) > 0 {
		if err := os.WriteFile(filepath.Join(workDir, "rail.json"), t.RailBytes, 0o644); err != nil {
			return fmt.Errorf("write rail.json: %w", err)
		}
	}
	return nil
}

// DiskStarterDir returns the literal on-disk starter directory path when t.Dir and t.StarterDir
// are non-empty and the resolved directory exists on disk as a non-symlink directory. It never
// trims whitespace from t.StarterDir, matching CopyStarter, ListStarterFiles, and ReadStarterFile.
// Returns ("", false, nil) when unset or os.ErrNotExist, and returns an error on symlinks,
// non-directory targets, or unexpected stat errors.
func (t Task) DiskStarterDir() (string, bool, error) {
	if t.Dir == "" || t.StarterDir == "" {
		return "", false, nil
	}
	starterRoot := filepath.Clean(filepath.Join(t.Dir, t.StarterDir))
	st, err := os.Lstat(starterRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("starter directory %q is a symlink; symlinks are not permitted as disk starter roots", starterRoot)
	}
	if !st.IsDir() {
		return "", false, fmt.Errorf("starter directory %q is not a directory", starterRoot)
	}
	return starterRoot, true, nil
}

func openPinnedDiskStarterRoot(starterRoot string) (*os.Root, error) {
	st, err := os.Lstat(starterRoot)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("starter directory %q is a symlink; symlinks are not permitted as disk starter roots", starterRoot)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("starter directory %q is not a directory", starterRoot)
	}
	root, err := os.OpenRoot(starterRoot)
	if err != nil {
		return nil, err
	}
	rootSt, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(st, rootSt) {
		_ = root.Close()
		return nil, fmt.Errorf("starter directory %q changed during open", starterRoot)
	}
	return root, nil
}

// IsValidGitFileContent reports whether data strictly matches Git's single-line root `.git`
// gitfile form (`gitdir: <path>`) within MaxGitFileBytes. It rejects empty, whitespace-only,
// multiline, and NUL-containing targets and never inspects the filesystem.
func IsValidGitFileContent(data []byte) bool {
	const prefix = "gitdir: "
	if len(data) < len(prefix) || len(data) > MaxGitFileBytes || !bytes.HasPrefix(data, []byte(prefix)) {
		return false
	}
	rest := bytes.TrimRight(data[len(prefix):], "\r\n")
	if len(rest) == 0 || bytes.IndexByte(rest, 0) >= 0 || bytes.IndexAny(rest, "\r\n") >= 0 {
		return false
	}
	return strings.TrimSpace(string(rest)) != ""
}

// IsRootGitMetadataFileInRoot nonblockingly validates Git's regular-file root `.git`
// gitfile form (`gitdir: <path>`) used by `git init --separate-git-dir` and `git worktree`
// layouts without ever opening, stating, or following the target path named inside `.git`.
func IsRootGitMetadataFileInRoot(cur *os.Root, name string, st os.FileInfo) bool {
	const prefixLen = int64(len("gitdir: "))
	if cur == nil || name != ".git" || st == nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return false
	}
	if st.Size() < prefixLen || st.Size() > MaxGitFileBytes {
		return false
	}
	f, fst, _, err := OpenRegularFileNonBlockInRoot(cur, name)
	if err != nil {
		return false
	}
	defer f.Close()
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) || fst.Size() < prefixLen || fst.Size() > MaxGitFileBytes {
		return false
	}
	lr := &io.LimitedReader{R: f, N: MaxGitFileBytes + 1}
	data, err := io.ReadAll(lr)
	if err != nil || lr.N <= 0 || int64(len(data)) > MaxGitFileBytes {
		return false
	}
	return IsValidGitFileContent(data)
}

func listDiskStarterFilesInRoot(cur *os.Root, relDir string, isExcluded func(string) bool, files *[]string) error {
	df, err := cur.Open(".")
	if err != nil {
		return err
	}
	entries, rerr := df.ReadDir(-1)
	_ = df.Close()
	if rerr != nil {
		return rerr
	}
	for _, e := range entries {
		name := e.Name()
		slashRel := name
		if relDir != "" {
			slashRel = relDir + "/" + name
		}
		st, err := cur.Lstat(name)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.IsDir() {
			if name == "node_modules" || name == "dist" || name == ".git" || name == ".qwen" {
				continue
			}
			subRoot, err := cur.OpenRoot(name)
			if err != nil {
				return err
			}
			subSt, serr := subRoot.Stat(".")
			if serr != nil {
				_ = subRoot.Close()
				return serr
			}
			if !os.SameFile(st, subSt) {
				_ = subRoot.Close()
				return fmt.Errorf("starter directory %q changed during listing", slashRel)
			}
			lerr := listDiskStarterFilesInRoot(subRoot, slashRel, isExcluded, files)
			_ = subRoot.Close()
			if lerr != nil {
				return lerr
			}
			continue
		}
		if !st.Mode().IsRegular() {
			continue
		}
		if relDir == "" && name == ".git" && IsRootGitMetadataFileInRoot(cur, name, st) {
			continue
		}
		if isExcluded(slashRel) {
			continue
		}
		*files = append(*files, slashRel)
	}
	return nil
}

// ListStarterFiles returns the sorted relative slash paths of all regular files in the task's
// starter template, checking the on-disk starter directory first (when t.Dir is set) and falling
// back to the embedded BuiltinFS. It excludes rail.json (overlaid per task by CopyStarter) and
// package-lock.json (which may be rewritten by npm install).
func (t Task) ListStarterFiles() ([]string, error) {
	if t.StarterDir == "" {
		return nil, nil
	}
	isExcluded := func(rel string) bool {
		return rel == "rail.json" || rel == "package-lock.json" ||
			rel == ".env" || strings.HasPrefix(rel, ".env.")
	}
	starterRoot, hasDisk, err := t.DiskStarterDir()
	if err != nil {
		return nil, err
	}
	if hasDisk {
		srcRoot, err := openPinnedDiskStarterRoot(starterRoot)
		if err != nil {
			return nil, err
		}
		defer srcRoot.Close()
		var files []string
		if err := listDiskStarterFilesInRoot(srcRoot, "", isExcluded, &files); err != nil {
			return nil, err
		}
		sort.Strings(files)
		return files, nil
	}
	if bFS := builtintasks.BuiltinFS(); bFS != nil {
		embRoot := strings.TrimPrefix(path.Clean(path.Join(t.ID, t.StarterDir)), "/")
		if embRoot != "" && embRoot != "." && embRoot != ".." && !strings.HasPrefix(embRoot, "../") {
			if _, err := fs.Stat(bFS, embRoot); err == nil {
				sub, err := fs.Sub(bFS, embRoot)
				if err != nil {
					return nil, err
				}
				var files []string
				err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, walkErr error) error {
					if walkErr != nil || p == "." {
						return walkErr
					}
					if d.IsDir() {
						n := d.Name()
						if n == "node_modules" || n == "dist" || n == ".git" || n == ".qwen" {
							return fs.SkipDir
						}
						return nil
					}
					if !d.Type().IsRegular() {
						return nil
					}
					if p == ".git" {
						if data, rerr := readBoundedFSFile(sub, p, MaxGitFileBytes); rerr == nil && IsValidGitFileContent(data) {
							return nil
						}
					}
					if isExcluded(p) {
						return nil
					}
					files = append(files, p)
					return nil
				})
				if err != nil {
					return nil, err
				}
				sort.Strings(files)
				return files, nil
			}
		}
	}
	return nil, os.ErrNotExist
}

// ReadStarterFile reads a file at relPath from the task's starter template,
// checking the on-disk starter directory first (when t.Dir is set, matching CopyStarter)
// and falling back to the embedded BuiltinFS. On-disk reads are root-relative, nonblocking,
// require regular files (no symlinks/FIFOs/devices), and enforce maxStarterFileBytes.
func (t Task) ReadStarterFile(relPath string) ([]byte, error) {
	clean, err := validateStarterRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if t.StarterDir == "" {
		return nil, os.ErrNotExist
	}
	if starterRoot, hasDisk, err := t.DiskStarterDir(); err != nil {
		return nil, err
	} else if hasDisk {
		srcRoot, err := openPinnedDiskStarterRoot(starterRoot)
		if err != nil {
			return nil, err
		}
		defer srcRoot.Close()
		return ReadBoundedRegularFileInRoot(srcRoot, clean, maxStarterFileBytes)
	}
	if bFS := builtintasks.BuiltinFS(); bFS != nil {
		embRoot := strings.TrimPrefix(path.Clean(path.Join(t.ID, t.StarterDir)), "/")
		if embRoot != "" && embRoot != "." && embRoot != ".." && !strings.HasPrefix(embRoot, "../") {
			embPath := path.Clean(path.Join(embRoot, clean))
			if strings.HasPrefix(embPath, embRoot+"/") {
				return readBoundedFSFile(bFS, embPath, maxStarterFileBytes)
			}
		}
	}
	return nil, os.ErrNotExist
}

func readBoundedFSFile(fsys fs.FS, name string, maxBytes int64) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("starter file %q is not a regular file", name)
		}
		if fi.Size() > maxBytes {
			return nil, fmt.Errorf("starter file %q exceeds %d byte limit (%d bytes)", name, maxBytes, fi.Size())
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("starter file %q exceeds %d byte limit", name, maxBytes)
	}
	return data, nil
}

func validateStarterRelPath(relPath string) (string, error) {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsAny(relPath, "\\\x00") {
		return "", fmt.Errorf("invalid starter relative path %q", relPath)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid starter relative path %q", relPath)
		}
	}
	clean := path.Clean(relPath)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("invalid starter relative path %q", relPath)
	}
	return clean, nil
}

func loadFromFS(fsys fs.FS, id, suiteVersion string) (Task, error) {
	raw, err := fs.ReadFile(fsys, path.Join(id, "task.json"))
	if err != nil {
		return Task{}, err
	}
	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return Task{}, err
	}
	if t.ID == "" {
		t.ID = id
	}
	pf := t.PromptFile
	if pf == "" {
		pf = "PROMPT.md"
	}
	var pBytes []byte
	if suiteVersion == SuiteVersionV2 {
		if v2Bytes, v2Err := fs.ReadFile(fsys, path.Join(id, "PROMPT_v2.md")); v2Err == nil {
			pBytes = v2Bytes
			t.PromptFile = "PROMPT_v2.md"
		}
		t.SuiteVersion = SuiteVersionV2
		t.TaskVersion = SuiteVersionV2
		t.ProtocolVersion = SuiteVersionV2
	}
	if len(pBytes) == 0 {
		pBytes, err = fs.ReadFile(fsys, path.Join(id, pf))
		if err != nil {
			return Task{}, fmt.Errorf("read embedded prompt for %s: %w", t.ID, err)
		}
	}
	t.Prompt = string(pBytes)

	rf := t.RubricFile
	if rf == "" {
		rf = "rubric.md"
	}
	if rBytes, err := fs.ReadFile(fsys, path.Join(id, rf)); err == nil {
		t.Rubric = string(rBytes)
	} else {
		t.Rubric = defaultCustomRubric
	}
	if t.Scene != nil && t.Scene.Rail != "" {
		if rb, err := fs.ReadFile(fsys, path.Join(id, t.Scene.Rail)); err == nil {
			t.RailBytes = rb
		}
	}
	applyDefaults(&t)
	return t, nil
}

func loadFromDir(td, suiteVersion string) (Task, error) {
	raw, err := os.ReadFile(filepath.Join(td, "task.json"))
	if err != nil {
		return Task{}, err
	}
	var t Task
	if err := json.Unmarshal(raw, &t); err != nil {
		return Task{}, err
	}
	t.Dir = td
	if t.ID == "" {
		t.ID = filepath.Base(td)
	}
	pf := t.PromptFile
	if pf == "" {
		pf = "PROMPT.md"
	}
	var pBytes []byte
	if suiteVersion == SuiteVersionV2 {
		if v2Bytes, v2Err := os.ReadFile(filepath.Join(td, "PROMPT_v2.md")); v2Err == nil {
			pBytes = v2Bytes
			t.PromptFile = "PROMPT_v2.md"
		}
		t.SuiteVersion = SuiteVersionV2
		t.TaskVersion = SuiteVersionV2
		t.ProtocolVersion = SuiteVersionV2
	}
	if len(pBytes) == 0 {
		pBytes, err = os.ReadFile(filepath.Join(td, pf))
		if err != nil {
			return Task{}, fmt.Errorf("read prompt for %s: %w", t.ID, err)
		}
	}
	t.Prompt = string(pBytes)

	rf := t.RubricFile
	if rf == "" {
		rf = "rubric.md"
	}
	if rBytes, err := os.ReadFile(filepath.Join(td, rf)); err == nil {
		t.Rubric = string(rBytes)
	} else {
		t.Rubric = defaultCustomRubric
	}
	if t.Scene != nil && t.Scene.Rail != "" {
		if rb, err := os.ReadFile(filepath.Join(td, t.Scene.Rail)); err == nil {
			t.RailBytes = rb
		}
	}
	applyDefaults(&t)
	return t, nil
}

func applyDefaults(t *Task) {
	if t.SuiteVersion == "" {
		t.SuiteVersion = "1.0"
	}
	if t.TaskVersion == "" {
		t.TaskVersion = "1.0"
	}
	if t.ProtocolVersion == "" {
		t.ProtocolVersion = "1.0"
	}
	if t.Scene != nil {
		if t.Scene.Capture.Width == 0 {
			t.Scene.Capture.Width = 1920
		}
		if t.Scene.Capture.Height == 0 {
			t.Scene.Capture.Height = 1080
		}
		if t.Scene.Capture.FPS == 0 {
			if t.Scene.Tier == "anchored" {
				t.Scene.Capture.FPS = 30
			} else {
				t.Scene.Capture.FPS = 24
			}
		}
		if t.Video.Width == 0 {
			t.Video.Width = t.Scene.Capture.Width
		}
		if t.Video.Height == 0 {
			t.Video.Height = t.Scene.Capture.Height
		}
		if t.Video.FPS == 0 {
			t.Video.FPS = t.Scene.Capture.FPS
		}
		if t.Video.DurationS == 0 {
			t.Video.DurationS = int(t.Scene.DurationS)
		}
	}
	if t.Video.Width == 0 {
		t.Video.Width = 1280
	}
	if t.Video.Height == 0 {
		t.Video.Height = 720
	}
	if t.Video.FPS == 0 {
		t.Video.FPS = 24
	}
	if t.Video.DurationS == 0 {
		t.Video.DurationS = 16
	}
}

func copyDiskTree(src, dst string) error {
	srcRoot, err := openPinnedDiskStarterRoot(src)
	if err != nil {
		return err
	}
	defer srcRoot.Close()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return copyDiskTreeInRoot(srcRoot, "", dst)
}

func copyDiskTreeInRoot(cur *os.Root, relDir, dstDir string) error {
	df, err := cur.Open(".")
	if err != nil {
		return err
	}
	entries, rerr := df.ReadDir(-1)
	_ = df.Close()
	if rerr != nil {
		return rerr
	}
	for _, e := range entries {
		name := e.Name()
		displayRel := name
		if relDir != "" {
			displayRel = relDir + "/" + name
		}
		st, err := cur.Lstat(name)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("starter entry %q is a symlink; symlinks are not permitted in disk starters", displayRel)
		}
		if st.IsDir() {
			if name == "node_modules" || name == "dist" || name == ".git" {
				continue
			}
			subDst := filepath.Join(dstDir, name)
			if err := os.MkdirAll(subDst, 0o755); err != nil {
				return err
			}
			subRoot, err := cur.OpenRoot(name)
			if err != nil {
				return err
			}
			subSt, serr := subRoot.Stat(".")
			if serr != nil {
				_ = subRoot.Close()
				return serr
			}
			if !os.SameFile(st, subSt) {
				_ = subRoot.Close()
				return fmt.Errorf("starter directory %q changed during copy", displayRel)
			}
			cerr := copyDiskTreeInRoot(subRoot, displayRel, subDst)
			_ = subRoot.Close()
			if cerr != nil {
				return cerr
			}
			continue
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("starter entry %q is not a regular file", displayRel)
		}
		if relDir == "" && name == ".git" && IsRootGitMetadataFileInRoot(cur, name, st) {
			continue
		}
		in, _, _, err := OpenRegularFileNonBlockInRoot(cur, name)
		if err != nil {
			return fmt.Errorf("open starter file %q: %w", displayRel, err)
		}
		target := filepath.Join(dstDir, name)
		out, oerr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if oerr != nil {
			_ = in.Close()
			return oerr
		}
		_, copyErr := io.Copy(out, in)
		closeInErr := in.Close()
		closeOutErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeOutErr != nil {
			return closeOutErr
		}
		if closeInErr != nil {
			return closeInErr
		}
	}
	return nil
}

func copyEmbeddedTree(fsys fs.FS, dst string) error {
	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == "." {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if p == ".git" && d.Type().IsRegular() {
			if data, rerr := readBoundedFSFile(fsys, p, MaxGitFileBytes); rerr == nil && IsValidGitFileContent(data) {
				return nil
			}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		raw, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
}

func sanitizeID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "custom"
	}
	return res
}

// JudgeText is a text compiled into this binary that only judges may read.
type JudgeText struct {
	Name string
	Data []byte
}

// EmbeddedJudgeTexts returns the rubrics and checklist questions exactly as they are stored in
// this binary, so the copy of the CLI given to an agent can be stripped of them.
func EmbeddedJudgeTexts() []JudgeText {
	var out []JudgeText
	seen := map[string]bool{}
	add := func(name string, data []byte) {
		if len(data) > 0 && !seen[string(data)] {
			seen[string(data)] = true
			out = append(out, JudgeText{Name: name, Data: data})
		}
	}
	add("the custom-task rubric", []byte(defaultCustomRubric))
	bFS := builtintasks.BuiltinFS()
	rubrics, _ := fs.Glob(bFS, "*/*rubric*")
	for _, name := range rubrics {
		if raw, err := fs.ReadFile(bFS, name); err == nil {
			add(name, raw)
		}
	}
	defs, _ := fs.Glob(bFS, "*/task.json")
	for _, name := range defs {
		raw, err := fs.ReadFile(bFS, name)
		if err != nil {
			continue
		}
		var t Task
		if json.Unmarshal(raw, &t) != nil || t.Scene == nil {
			continue
		}
		for _, item := range t.Scene.Checklist {
			// A question written with JSON escapes is not found verbatim, which stops the run.
			add(name+" checklist", []byte(item.Question))
		}
	}
	return out
}

const defaultCustomRubric = `# Custom Task — Judge Rubric

Score each criterion from 0 to 10 with file:line evidence:
1. **correctness** (weight 3): Meets every requirement in PROMPT.md and works cleanly.
2. **visual_and_ux** (weight 2): Visual polish, realism, framing, and lighting.
3. **architecture** (weight 2): Clean code organization, modularity, and maintainability.
4. **determinism_and_reliability** (weight 2): Zero errors, deterministic replay, and clean runtime.
`
