//go:build unix

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// crashServer serves the built scene. /case.js is the code of the test case. A request for /crash.js kills the
// Chrome that started last, or only its page.
const crashServer = `
import { createServer } from 'node:http';
import { execFileSync } from 'node:child_process';
import { readFileSync, existsSync } from 'node:fs';
const own = import.meta.dirname + '/';
const types = { html: 'text/html', js: 'text/javascript', css: 'text/css' };
createServer((req, res) => {
  const { pathname: path, search } = new URL(req.url, 'http://x');
  const pids = readFileSync(own + 'pids', 'utf8').trim().split('\n');
  if (path === '/case.js') {
    return res.writeHead(200, { 'Content-Type': types.js }).end('window.chromes = ' + pids.length + ';' + readFileSync(own + 'case.js', 'utf8'));
  }
  if (path === '/crash.js') {
    const pid = pids.pop();
    if (search === '?page') {
      const [profile] = readFileSync('/proc/' + pid + '/cmdline', 'utf8').match(/--user-data-dir=[^\s\0]+/);
      execFileSync('pkill', ['-KILL', '-f', '--', '--type=renderer.*' + profile]);
    } else process.kill(Number(pid), 'SIGKILL');
    return;
  }
  const file = 'dist' + (path === '/' ? '/index.html' : path);
  const known = existsSync(file);
  res.writeHead(known ? 200 : 404, { 'Content-Type': types[path === '/' ? 'html' : path.split('.').pop()] ?? 'application/json' });
  res.end(known ? readFileSync(file) : '');
}).listen(process.env.PORT, '127.0.0.1');
`

// A scene that crashes Chrome gets no pass by it. What had failed before stays the reason.
func TestLiveChromeThatCrashes(t *testing.T) {
	realChrome, err := findChrome()
	if err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, dir, err := st.NewRunDir(task.ID, "starter", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMeta(dir, runstore.RunMeta{
		ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, TaskVersion: task.TaskVersion,
		ProtocolVersion: task.ProtocolVersion, Harness: "starter", Model: "baseline",
	}); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "workspace")
	if err := task.CopyStarter(workDir); err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	replace := func(path, old, new string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), old) != 1 {
			t.Fatalf("%s no longer has one %s", path, old)
		}
		write(path, strings.Replace(string(raw), old, new, 1))
	}

	// All cases share one built scene. It is ready only when it has loaded the code of its case.
	main := filepath.Join(workDir, "src", "main.js")
	code, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	write(main, string(code)+`
const api = window.realismBench;
window.realismBench = window.lmark = undefined;
window.crash = (what = 'chrome') => new Promise(() => {
  const script = document.createElement('script');
  script.src = '/crash.js?' + what;
  document.head.append(script);
});
await new Promise((done) => {
  const script = document.createElement('script');
  script.src = '/case.js';
  script.onload = done;
  window.api = api;
  document.head.append(script);
});
window.realismBench = window.lmark = api;
`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, step := range []string{"npm ci --ignore-scripts", "npm run build"} {
		if code, out := runShell(ctx, workDir, step, 3*time.Minute, nil); code != 0 {
			t.Fatal(out)
		}
	}
	own := t.TempDir() // the rules for a submission do not allow such a server in the workspace
	write(filepath.Join(own, "server.mjs"), crashServer)
	config := filepath.Join(workDir, "realism.json")
	replace(config, `"npm ci --ignore-scripts"`, `"true"`)
	replace(config, `"npm run build"`, `"true"`)
	replace(config, `"node serve.mjs"`, `"node `+own+`/server.mjs"`)

	const (
		lost  = "the evaluator lost the connection to Chrome"
		again = "If the machine was the reason, evaluate the run again with `realism-bench eval`"
		seek5 = "{ const { seek } = api; let seeks = 0; api.seek = async (...args) => { if (++seeks === 5) { %s } return seek(...args); }; }"
		play0 = "{ const { play } = api; api.play = (t) => { play(t); if (t === 0) { %s } }; }"
	)
	in := func(where, code string) string { return strings.Replace(where, "%s", code, 1) }
	for _, tc := range []struct {
		name, code  string
		film, fps   bool
		fpsLost     bool // the first Chrome for the frame rate loses its connection before the page loads
		chromes     int  // that the evaluation starts
		first, last string
	}{
		{name: "in the checks", code: in(seek5, "await crash();"), chromes: 1, first: lost, last: again},
		{name: "in the checks, only the page", code: in(seek5, "await crash('page');"), chromes: 1, first: lost, last: again},
		{name: "in the film", film: true, chromes: 1, first: lost, last: again,
			code: "{ const { seek } = api; let seeks = 0; api.seek = async (...args) => { if (++seeks > 1 && args[0] > 0 && args[0] < 0.05) await crash(); return seek(...args); }; }"},
		{name: "in the frame rate", code: in(play0, "crash();"), fps: true, chromes: 2, first: lost, last: again},
		{name: "in the frame rate, after one that did not load the page", code: in(play0, "crash();"), fps: true, fpsLost: true, chromes: 3, first: lost, last: again},
		{name: "in the frame rate, after an exception", code: in(play0, "if (chromes < 3) throw new Error('no playback'); crash();"), fps: true, chromes: 3,
			first: "the frame rate could not be measured: ", last: again},
		{name: "after a broken rule", code: in(seek5, "document.createElement('canvas').getContext('2d').fillText('x', 0, 0); await crash();"), chromes: 1,
			first: "forbidden runtime API called: Canvas2D.fillText"},
		{name: "after a failed check", code: "{ const { getCamera } = api; api.getCamera = () => ({ ...getCamera(), vfovDeg: 1 }); }" + in(seek5, "await crash();"), chromes: 1,
			first: "camera pose did not follow rail.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Contains(tc.code, "'page'") {
				if _, err := os.Stat("/proc/self/cmdline"); err != nil {
					t.Skip("the server finds the process of the page through /proc")
				}
			}
			write(filepath.Join(own, "case.js"), tc.code)
			pids := filepath.Join(own, "pids")
			write(pids, "")
			script := `echo $$ >>'` + pids + "'\n"
			if tc.fpsLost {
				script += `if [ "$(wc -l <'` + pids + `')" -eq 2 ]; then ` + strings.TrimSpace(fakeDevTools(0, sceneSetupCalls)) + "; fi\n"
			}
			useChrome(t, script+`exec '`+realChrome+`' "$@"`)
			rep, err := Run(ctx, st, id, Options{VideoSeconds: 1, SkipVideo: !tc.film, SkipFPS: !tc.fps, CaptureWidth: 640, CaptureHeight: 360})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Passed || !strings.HasPrefix(rep.FailureReason, tc.first) || !strings.HasSuffix(rep.FailureReason, tc.last) {
				t.Errorf("passed=%v reason=%q, want %q … %q", rep.Passed, rep.FailureReason, tc.first, tc.last)
			}
			if len(rep.Warnings) > 0 {
				t.Errorf("warnings: %q", rep.Warnings)
			}
			if raw, err := os.ReadFile(pids); err != nil || len(strings.Fields(string(raw))) != tc.chromes {
				t.Errorf("started %d Chromes, want %d", len(strings.Fields(string(raw))), tc.chromes)
			}
			if _, err := os.Stat(filepath.Join(dir, "showcase.mp4")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the run holds a part of a film: %v", err)
			}
		})
	}
}
