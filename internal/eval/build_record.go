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
	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

var buildTimeout = 3 * time.Minute // a variable only for the tests

const (
	maxBuildRecord = 16 << 20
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

// sceneBuild is the result of a build. A build that worked but cannot be judged says why in unchecked.
type sceneBuild struct {
	code      int
	out       string
	record    *buildRecord // only since the season gate
	unchecked string
}

// buildScene builds dist/. Since the season gate our own script calls Vite, with a plugin that writes down what
// goes into the bundle. So the build that is judged and shown is the one that the record describes. An error is a
// fault of this machine, from before the build ran.
func buildScene(ctx context.Context, workDir string, cfg app.Config, pol Policy) (sceneBuild, error) {
	if pol.Gate < runstore.SeasonGate {
		if strings.TrimSpace(cfg.Build) == "" {
			return sceneBuild{}, nil
		}
		code, out := runShell(ctx, workDir, cfg.Build, buildTimeout, nil)
		return sceneBuild{code: code, out: out}, nil
	}

	dir, err := os.MkdirTemp("", "rb-build-")
	if err != nil {
		return sceneBuild{}, err
	}
	defer os.RemoveAll(dir)
	script, file := filepath.Join(dir, "build.mjs"), "record.json"
	if err := os.WriteFile(script, buildRecordScript, 0o600); err != nil {
		return sceneBuild{}, err
	}

	start := time.Now() // buildTimeout is for both builds together
	dist := filepath.Join(workDir, "dist")
	own, alone := "", onlyVite(workDir, cfg.Build)
	if !alone {
		code, out, took := runShellTimed(ctx, workDir, cfg.Build, buildTimeout, nil)
		if code != 0 {
			return sceneBuild{code: code, out: out}, nil
		}
		start = time.Now().Add(-took) // without the wait for what it left behind
		own, _ = HashDirSHA256(dist)  // empty if that is not possible
	}
	if err := os.RemoveAll(dist); err != nil { // a file that Vite did not write has no record
		if alone && !errors.Is(err, fs.ErrPermission) {
			return sceneBuild{}, err
		}
		return sceneBuild{code: 1, out: err.Error()}, nil // the scene made it so, and Vite could not clear it either
	}
	code, out := runShell(ctx, workDir, `node "$RB_BUILD_SCRIPT" "$RB_BUILD_RECORD"`, buildTimeout-time.Since(start),
		[]string{"RB_BUILD_SCRIPT=" + script, "RB_BUILD_RECORD=" + filepath.Join(dir, file)})
	built := sceneBuild{code: code, out: out}
	if code != 0 {
		return built, nil
	}
	if built.record, err = readBuildRecord(dir, file); err != nil {
		built.unchecked = fmt.Sprintf("the record of the build cannot be used: %v (last line of the build: %q)", err, tailLine(out))
		return built, nil
	}
	if !alone {
		hash, err := HashDirSHA256(dist)
		built.record.otherBuild = err != nil || hash != own
	}
	return built, nil
}

func readBuildRecord(dir, file string) (*buildRecord, error) {
	raw, err := tasks.ReadBoundedRegularFileInDir(dir, file, maxBuildRecord)
	if err != nil {
		return nil, err
	}
	var rec buildRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if len(rec.Modules) == 0 {
		return nil, errors.New("it names no files")
	}
	return &rec, nil
}

// uncheckedBundle is the reason of a run whose record is unusable. The code of the scene ran in that build, so it
// can be the cause as well as this machine. The run must not pass, and it breaks no rule that we could name.
func uncheckedBundle(cause, again string) string {
	return fmt.Sprintf("the files in the bundle could not be checked: %s. If the machine was the reason, %s", cause, again)
}

// findOdd names the first entry of a folder that is a link, no regular file or a folder of packages.
func findOdd(dir string) (odd string, err error) {
	count := 0
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if count++; count > scenefile.MaxFiles {
			return errors.New("too many files")
		}
		switch {
		case d.IsDir() && !isPackages(d.Name()), d.Type().IsRegular():
			return nil
		}
		odd = p
		return fs.SkipAll
	})
	return odd, err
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

var rePackageName = regexp.MustCompile(`(?i).*[\\/]node_modules[\\/]((?:@[^\\/]+[\\/])?[^\\/]+)`)

// addonHelpers are the files that an allowed addon of the pinned three needs, and that a scene may not use itself.
var addonHelpers = map[string]string{"examples/jsm/postprocessing/MaskPass.js": "examples/jsm/postprocessing/EffectComposer.js"}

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
	if err != nil {
		fail("the folder of the scene cannot be read")
		return
	}
	if rec.otherBuild {
		fail("the build command makes another dist/ than `vite build` alone, so the evaluator cannot check it")
	}
	if len(rec.Plugins) > 0 {
		res.Warnings = append(res.Warnings, "the Vite settings bring their own plugins, which could change the record of the bundle: "+strings.Join(rec.Plugins, ", "))
	}
	three, _ := filepath.EvalSymlinks(filepath.Join(root, "node_modules", "three"))
	hasThree, usesThree := declaresThree(root), false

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
	isPart := func(id, part string) bool { // of three
		files := moduleFiles(root, id)
		return len(files) > 0 && !slices.ContainsFunc(files, func(file string) bool {
			got, ok := below(three, real(file))
			return !ok || got != part
		})
	}
	judge := func(file string, importers []string) {
		by := "the bundle"
		own := slices.IndexFunc(importers, func(id string) bool { return !rePackageName.MatchString(id) })
		if len(importers) > 0 {
			by = name(importers[max(own, 0)])
		}
		to := real(file)
		if rel, ok := below(root, to); ok && !slices.ContainsFunc(strings.Split(rel, "/"), isPackages) {
			return
		}
		if part, ok := below(three, to); ok {
			usesThree = true
			if !hasThree && (own >= 0 || len(importers) == 0) {
				fail("%s: import of three, which package.json does not list in dependencies", by)
			}
			addon, isAddon := strings.CutPrefix(part, "examples/jsm/")
			switch {
			case strings.HasPrefix(part, "build/"), strings.HasPrefix(part, "src/"):
			case addonHelpers[part] != "" && len(importers) > 0 && !slices.ContainsFunc(importers, func(id string) bool { return !isPart(id, addonHelpers[part]) }):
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
			judge(file, importers)
		}
	}
	for _, id := range rec.Files {
		for _, file := range moduleFiles(root, id) {
			judge(file, nil) // also if it is a module, because an importer excuses nothing here
		}
	}
	if usesThree {
		// package-lock.json can name any archive for it, and a scene can bring its own node_modules.
		if hash, err := HashDirSHA256(three); err != nil || hash != pol.PinnedThreeSHA256 {
			fail("the installed three is not the one that npm has as version %s", pol.PinnedThreeVersion)
		}
	}
	for _, dir := range rec.PublicDirs {
		auditPublicDir(root, dir, fail)
	}
}

// auditPublicDir allows only plain files and folders, because Vite copies what a link leads to into dist/. No
// module and no scan of dist/ tells where a copy is from.
func auditPublicDir(root, dir string, fail func(string, ...any)) {
	dir = filepath.Clean(filepath.FromSlash(dir))
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return // it is optional
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || !strings.EqualFold(real, dir) {
		fail("the public folder is a link. Put the folder itself into the scene")
		return
	}
	if rel, ok := below(root, dir); !ok || slices.ContainsFunc(strings.Split(rel, "/"), isPackages) {
		fail("the public folder is outside of the scene or in a package")
		return
	}
	odd, err := findOdd(dir)
	switch rel, _ := below(root, odd); {
	case err != nil:
		fail("the public folder cannot be checked: %v", err)
	case isPackages(filepath.Base(odd)):
		fail("%s: the public folder must not have packages in it", rel)
	case odd != "":
		fail("%s: links are not allowed in the public folder. Put the file itself there", rel)
	}
}

// isPackages compares without case, because some file systems do.
func isPackages(folder string) bool { return strings.EqualFold(folder, "node_modules") }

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
