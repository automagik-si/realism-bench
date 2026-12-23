//go:build unix

package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// crashServer serves the built scene. A request for /crash.js kills the Chrome that started last, or only its
// page. It does so for each query as often as the file "crashes" says. With the query "seen" it only
// remembers the request, and /seen.js tells later pages.
const crashServer = `
import { createServer } from 'node:http';
import { execFileSync } from 'node:child_process';
import { readFileSync, existsSync } from 'node:fs';
const own = import.meta.dirname + '/';
const left = {};
const types = { html: 'text/html', js: 'text/javascript', css: 'text/css' };
createServer((req, res) => {
  const { pathname: path, search } = new URL(req.url, 'http://x');
  if (path === '/seen.js') return res.writeHead(200, { 'Content-Type': types.js }).end('window.seen = ' + ('?seen' in left));
  if (search === '?seen') left[search] = 0;
  if (path === '/crash.js') {
    left[search] ??= Number(readFileSync(own + 'crashes', 'utf8'));
    if (left[search]-- > 0) {
      const pid = readFileSync(own + 'pids', 'utf8').trim().split('\n').pop();
      if (existsSync(own + 'crash-page')) {
        const [profile] = readFileSync('/proc/' + pid + '/cmdline', 'utf8').match(/--user-data-dir=[^\s\0]+/);
        execFileSync('pkill', ['-KILL', '-f', '--', '--type=renderer.*' + profile]);
      } else process.kill(Number(pid), 'SIGKILL');
      return;
    }
  }
  const file = 'dist' + (path === '/' ? '/index.html' : path);
  const known = existsSync(file);
  res.writeHead(known || path === '/crash.js' ? 200 : 404, { 'Content-Type': types[path === '/' ? 'html' : path.split('.').pop()] ?? 'application/json' });
  res.end(known ? readFileSync(file) : '');
}).listen(process.env.PORT, '127.0.0.1');
`

// A Chrome that crashes once does not cost a good scene anything. A scene that crashes it on purpose gets
// nothing by it.
func TestLiveChromeThatCrashes(t *testing.T) {
	realChrome, err := findChrome()
	if err != nil {
		t.Skip("Chrome not installed:", err)
	}
	task, err := tasks.Load("r-rain-window")
	if err != nil {
		t.Fatal(err)
	}
	const (
		start = `
const api = window.realismBench;
const { seek, play, getCamera } = api;
const crash = (part, file = 'crash') => new Promise((done) => {
  const script = document.createElement('script');
  script.src = '/' + file + '.js?' + part;
  script.onload = done;
  document.head.append(script);
});
let seeks = 0;
`
		inChecks = "api.seek = async (...args) => { if (++seeks === 5) await crash('checks'); return seek(...args); };\n"
		inFilm   = "api.seek = async (...args) => { if (++seeks > 1 && args[0] > 0 && args[0] < 0.05) await crash('film'); return seek(...args); };\n"
		inRate   = "api.play = (t) => { play(t); if (t === 0) crash('rate'); };\n"
		once     = "so this part was measured again from its start"
		text     = "document.createElement('canvas').getContext('2d').fillText('x', 0, 0);\n"
	)
	cases := []struct {
		name, code string
		crashes    int
		page       bool // only the page crashes
		chromes    int  // that the evaluation starts
		reason     string
		warning    string
	}{
		{name: "in the checks", code: inChecks, crashes: 1, chromes: 3, warning: "during the checks, " + once},
		{name: "in the checks, only the page", code: inChecks, crashes: 1, page: true, chromes: 3, warning: "during the checks, " + once},
		{name: "in the film", code: inFilm, crashes: 1, chromes: 3, warning: "during the film, " + once},
		{name: "in the frame rate", code: inRate, crashes: 1, chromes: 3, warning: "during the frame rate, " + once},
		{name: "in both attempts at the frame rate", code: inRate, crashes: 2, chromes: 3, reason: "Chrome was lost twice in this evaluation, the second time during the frame rate. If the machine was the reason, evaluate the run again with `realism-bench eval`"},
		{name: "in the second attempt at the frame rate, after an exception", code: "await crash('', 'seen');\n" + strings.Replace(inRate, "crash('rate')", "{ crash(window.seen ? 'rate' : 'seen'); if (!window.seen) throw new Error('no playback'); }", 1), crashes: 1, chromes: 3, reason: "Chrome was lost during the frame rate, which is not measured again because it was the last attempt. If the machine was the reason, evaluate the run again"},
		{name: "twice in the checks", code: inChecks, crashes: 2, chromes: 2, reason: "Chrome was lost twice in this evaluation, the second time during the checks"},
		{name: "in the checks and in the frame rate", code: inChecks + inRate, crashes: 1, chromes: 3, reason: "Chrome was lost twice in this evaluation, the second time during the frame rate"},
		{name: "after a broken rule", code: text + inChecks, crashes: 1, chromes: 1, reason: "forbidden runtime API called: Canvas2D.fillText"},
		{name: "after a broken rule in the same step", code: strings.Replace(inChecks, "await crash('checks')", "{ "+strings.TrimSpace(text)+" await crash('checks'); }", 1), crashes: 1, chromes: 1, reason: "forbidden runtime API called: Canvas2D.fillText"},
		{name: "after a failed check", code: "api.getCamera = () => ({ ...getCamera(), vfovDeg: 1 });\n" + inChecks, crashes: 1, chromes: 1, reason: "camera pose did not follow rail.json"},
		{name: "in the live playback", code: "api.play = (t) => { play(t); if (t > 0) crash('playback'); };\n", crashes: 1, chromes: 1, reason: "because the live playback is done only once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := runstore.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			id, dir, err := st.NewRunDir(task.ID, "starter", "test")
			if err != nil {
				t.Fatal(err)
			}
			workDir := filepath.Join(dir, "workspace")
			if err := task.CopyStarter(workDir); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveMeta(dir, runstore.RunMeta{
				ID: id, Task: task.ID, SuiteVersion: task.SuiteVersion, TaskVersion: task.TaskVersion,
				ProtocolVersion: task.ProtocolVersion, Harness: "starter", Model: "baseline",
			}); err != nil {
				t.Fatal(err)
			}
			own := t.TempDir() // the rules for a submission do not allow such a server in the workspace
			pids := filepath.Join(own, "pids")
			useChrome(t, `echo $$ >>'`+pids+`'; exec '`+realChrome+`' "$@"`)
			main := filepath.Join(workDir, "src", "main.js")
			code, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			files := map[string]string{main: string(code) + start + tc.code, filepath.Join(own, "server.mjs"): crashServer, filepath.Join(own, "crashes"): fmt.Sprint(tc.crashes)}
			if tc.page {
				if _, err := os.Stat("/proc/self/cmdline"); err != nil {
					t.Skip("the server finds the process of the page through /proc")
				}
				files[filepath.Join(own, "crash-page")] = ""
			}
			config, err := os.ReadFile(filepath.Join(workDir, "realism.json"))
			if err != nil {
				t.Fatal(err)
			}
			const serve = `"serve": "node serve.mjs"`
			if strings.Count(string(config), serve) != 1 {
				t.Fatalf("realism.json no longer has %s", serve)
			}
			files[filepath.Join(workDir, "realism.json")] = strings.Replace(string(config), serve, `"serve": "node `+own+`/server.mjs"`, 1)
			for name, text := range files {
				if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			rep, err := Run(ctx, st, id, Options{VideoSeconds: 1, CaptureWidth: 640, CaptureHeight: 360})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Passed != (tc.reason == "") || !strings.Contains(rep.FailureReason, tc.reason) {
				t.Errorf("passed=%v reason=%q, want %q", rep.Passed, rep.FailureReason, tc.reason)
			}
			if got := strings.Join(rep.Warnings, "\n"); strings.Count(got, once) > 1 || !strings.Contains(got, tc.warning) {
				t.Errorf("warnings %q, want %q", got, tc.warning)
			}
			if raw, err := os.ReadFile(pids); err != nil || len(strings.Fields(string(raw))) != tc.chromes {
				t.Errorf("started %d Chromes, want %d", len(strings.Fields(string(raw))), tc.chromes)
			}
			film, _ := os.Stat(filepath.Join(dir, "showcase.mp4"))
			if tc.reason == "" && (rep.AvgFPS <= 0 || rep.VideoFile == "" || film == nil || len(rep.CheckpointShots) != len(task.Scene.CheckpointsS)) {
				t.Errorf("a part of the results is missing: %+v", rep)
			}
			if (film != nil) != (rep.VideoFile != "") {
				t.Errorf("film on disk: %v, in the report: %q", film != nil, rep.VideoFile)
			}
		})
	}
}
