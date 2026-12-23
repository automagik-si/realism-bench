package eval

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const (
	buildTimeout   = 3 * time.Minute
	maxBuildRecord = 16 << 20
	maxPublicFiles = 10000
	maxPathLength  = 4096
)

//go:embed build_record.mjs
var buildRecordScript []byte

// buildRecord is what build_record.mjs writes down.
type buildRecord struct {
	Modules    map[string][]string `json:"modules"`
	Files      []string            `json:"files"`
	PublicDirs []string            `json:"public_dirs"`
	Plugins    []string            `json:"plugins"`

	otherBuild bool // the build command of the scene makes something else than Vite alone
}

// buildScene builds dist/. Since the season gate our own script calls Vite, with a plugin that writes down what
// goes into the bundle. So the build that is judged and shown is the one that the record describes.
func buildScene(ctx context.Context, workDir string, cfg app.Config, pol Policy) (*buildRecord, int, string) {
	if pol.Gate < runstore.SeasonGate {
		if strings.TrimSpace(cfg.Build) == "" {
			return nil, 0, ""
		}
		code, out := runShell(ctx, workDir, cfg.Build, buildTimeout, nil)
		return nil, code, out
	}

	dist := filepath.Join(workDir, "dist")
	var own string
	if !onlyVite(workDir, cfg.Build) {
		if code, out := runShell(ctx, workDir, cfg.Build, buildTimeout, nil); code != 0 {
			return nil, code, out
		}
		own, _ = HashDirSHA256(dist)
	}
	if err := os.RemoveAll(dist); err != nil { // a file that Vite did not write has no record
		return nil, 1, err.Error()
	}
	dir, err := os.MkdirTemp("", "rb-build-")
	if err != nil {
		return nil, 1, err.Error()
	}
	defer os.RemoveAll(dir)
	script, file := filepath.Join(dir, "build.mjs"), "record.json"
	if err := os.WriteFile(script, buildRecordScript, 0o600); err != nil {
		return nil, 1, err.Error()
	}
	code, out := runShell(ctx, workDir, `node "$RB_BUILD_SCRIPT" "$RB_BUILD_RECORD"`, buildTimeout,
		[]string{"RB_BUILD_SCRIPT=" + script, "RB_BUILD_RECORD=" + filepath.Join(dir, file)})
	if code != 0 {
		return nil, code, out
	}
	raw, err := tasks.ReadBoundedRegularFileInDir(dir, file, maxBuildRecord)
	if err != nil {
		return nil, 0, out
	}
	var rec buildRecord
	if json.Unmarshal(raw, &rec) != nil || len(rec.Modules) == 0 {
		return nil, 0, out
	}
	if own != "" {
		built, _ := HashDirSHA256(dist)
		rec.otherBuild = built != own
	}
	return &rec, 0, out
}

// onlyVite says whether the build command is the one of the starter scene, with nothing before or after it.
func onlyVite(workDir, build string) bool {
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	raw, err := tasks.ReadBoundedRegularFileInDir(workDir, "package.json", maxStarterFileBytes)
	return err == nil && json.Unmarshal(raw, &pkg) == nil && strings.TrimSpace(build) == "npm run build" &&
		pkg.Scripts["build"] == "vite build" && pkg.Scripts["prebuild"] == "" && pkg.Scripts["postbuild"] == ""
}

var rePackageName = regexp.MustCompile(`.*[\\/]node_modules[\\/]((?:@[^\\/]+[\\/])?[^\\/]+)`)

// auditBuild judges every file in the bundle by its real place. It must be a file of the scene, or a part of
// three that scenes may use. Vite has followed aliases, links and settings already.
func auditBuild(workDir string, pol Policy, rec *buildRecord, res *AuditResult) {
	fail := func(format string, args ...any) {
		res.ZeroAssetOK = false
		if v := fmt.Sprintf(format, args...); !slices.Contains(res.ImportViolations, v) {
			res.ImportViolations = append(res.ImportViolations, v)
		}
	}
	root, err := filepath.Abs(workDir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil || rec == nil {
		// It must not pass, and a scene must not avoid its verdict by breaking the record.
		fail("Vite built the scene, but left no record of the files in the bundle. The evaluator cannot check them")
		return
	}
	if rec.otherBuild {
		fail("the build command makes another dist/ than `vite build` alone, so the evaluator cannot check it")
	}
	if len(rec.Plugins) > 0 {
		res.Warnings = append(res.Warnings, "the Vite settings bring their own plugins, which could change the record of the bundle: "+strings.Join(rec.Plugins, ", "))
	}
	three, _ := filepath.EvalSymlinks(filepath.Join(root, "node_modules", "three"))
	hasThree := declaresThree(root)

	real := func(file string) string {
		if to, err := filepath.EvalSymlinks(file); err == nil {
			return to
		}
		return file
	}
	name := func(id string) string {
		for _, file := range moduleFiles(root, id) {
			if rel, ok := below(root, file); ok {
				return rel
			}
		}
		return "the bundle"
	}
	inThree := func(id string) bool { // which may use every part of itself
		return slices.ContainsFunc(moduleFiles(root, id), func(file string) bool {
			_, ok := below(three, real(file))
			return ok
		})
	}
	judge := func(file string, importers []string) {
		by, fromThree := "the bundle", len(importers) > 0
		if i := slices.IndexFunc(importers, func(id string) bool { return !inThree(id) }); i >= 0 {
			by, fromThree = name(importers[i]), false
		}
		to := real(file)
		if rel, ok := below(root, to); ok && !slices.Contains(strings.Split(rel, "/"), "node_modules") {
			return
		}
		if part, ok := below(three, to); ok {
			if !hasThree {
				fail("%s: import of three, which package.json does not list in dependencies", by)
			}
			addon, isAddon := strings.CutPrefix(part, "examples/jsm/")
			switch {
			case fromThree, strings.HasPrefix(part, "build/"), strings.HasPrefix(part, "src/"):
			case isAddon:
				if broken := packageRule("three/addons/"+addon, pol); broken != "" {
					fail("%s: %s", by, broken)
				}
			default:
				fail("%s: disallowed import %q", by, "three/"+part)
			}
			return
		}
		if m := rePackageName.FindStringSubmatch(to); m != nil {
			fail("%s: code of the package %q is in the bundle", by, filepath.ToSlash(m[1]))
			return
		}
		fail("%s: a file from outside of the scene is in the bundle", by)
	}

	judged := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(rec.Modules)) {
		if strings.HasPrefix(id, "\x00") && !filepath.IsAbs(id[1:]) {
			continue // helpers of Vite
		}
		importers := slices.Sorted(slices.Values(rec.Modules[id]))
		files := moduleFiles(root, id)
		if len(files) == 0 {
			fail("a part of the bundle is no file: %.100q", id)
		}
		for _, file := range files {
			judged[file] = true
			judge(file, importers)
		}
	}
	for _, id := range rec.Files {
		for _, file := range moduleFiles(root, id) {
			if filepath.Base(file) == "package.json" && !rePackageName.MatchString(file) {
				continue // Vite looks for settings in the ones of the scene and of the folders around it
			}
			if !judged[file] {
				judge(file, nil)
			}
		}
	}
	for _, dir := range rec.PublicDirs {
		auditPublicDir(root, dir, fail)
	}
}

// auditPublicDir looks for links, because Vite copies this folder as it is. The scans of dist/ read the copies.
func auditPublicDir(root, dir string, fail func(string, ...any)) {
	count := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if count++; count > maxPublicFiles {
			return errors.New("too many files")
		}
		if d.Type()&fs.ModeSymlink == 0 && p != dir {
			return nil
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return err
		}
		if rel, ok := below(root, real); !ok || slices.Contains(strings.Split(rel, "/"), "node_modules") {
			fail("the public folder has files from outside of the scene")
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		fail("the public folder cannot be checked: %v", err)
	}
}

// moduleFiles are the files that the id of a module can mean. An id can end with a query, and a name can have
// the same signs. An id that is no full path starts at the folder of the scene, where Vite runs. No path is longer
// than maxPathLength, but a query can be.
func moduleFiles(root, id string) (files []string) {
	id = strings.TrimPrefix(id, "\x00")
	for {
		if len(id) <= maxPathLength {
			file := filepath.FromSlash(id)
			if !filepath.IsAbs(file) {
				file = filepath.Join(root, file)
			}
			if at, err := os.Stat(file); err == nil && !at.IsDir() {
				files = append(files, file)
			}
		}
		cut := strings.LastIndexAny(id, "?#")
		if cut < 0 {
			return files
		}
		id = id[:cut]
	}
}

// below gives a path relative to a folder, if it is in there.
func below(dir, file string) (string, bool) {
	if dir == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, filepath.FromSlash(file))
	return filepath.ToSlash(rel), err == nil && filepath.IsLocal(rel)
}

func declaresThree(root string) bool {
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	raw, err := tasks.ReadBoundedRegularFileInDir(root, "package.json", maxStarterFileBytes)
	return err == nil && json.Unmarshal(raw, &pkg) == nil && pkg.Dependencies["three"] != ""
}
