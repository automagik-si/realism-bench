package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/runstore"
)

// Session usage accounting for the Codex, Claude Code and Antigravity (agy) harnesses.
// The counting rules and the evidence behind them are in docs/rfc-session-usage-accounting.md.

// maxJSONLLine bounds the memory one record can take; real session logs stay well below it.
const maxJSONLLine = 64 << 20

// jsonlScanner reads JSONL records up to maxJSONLLine and skips larger ones. bufio.Scanner stops
// for good at the first line larger than its buffer, which silently dropped the rest of a session
// log. Skipped records and read errors are reported on stderr: the totals may be incomplete.
type jsonlScanner struct {
	r    *bufio.Reader
	name string
	line []byte
	err  error
}

func newJSONLScanner(r io.Reader, name string) *jsonlScanner {
	return &jsonlScanner{r: bufio.NewReaderSize(r, 64*1024), name: name}
}

func (s *jsonlScanner) Scan() bool {
	if s.err != nil {
		return false
	}
	s.line = s.line[:0]
	size := 0
	for {
		chunk, err := s.r.ReadSlice('\n')
		if size += len(chunk); size <= maxJSONLLine {
			s.line = append(s.line, chunk...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		s.err = err
		if err != nil && err != io.EOF {
			warnUsage("reading %s stopped early, totals are incomplete: %v", s.name, err)
		}
		if size > maxJSONLLine {
			warnUsage("skipped a %d-byte record in %s, totals may be incomplete", size, s.name)
			s.line, size = nil, 0
			if err == nil {
				continue
			}
		}
		return len(s.line) > 0
	}
}

// Bytes returns the current record; it is valid until the next Scan.
func (s *jsonlScanner) Bytes() []byte { return s.line }
func (s *jsonlScanner) Text() string  { return string(s.line) }

// Err returns the read error that ended the scan, or nil at the end of the file.
func (s *jsonlScanner) Err() error {
	if s.err == io.EOF {
		return nil
	}
	return s.err
}

func warnUsage(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "WARN: usage telemetry: "+format+"\n", args...)
}

// addServed counts tokens under the model name exactly as the log gives it.
func addServed(u *runstore.UsageInfo, model string, tokens int64) {
	if tokens <= 0 {
		return
	}
	if strings.TrimSpace(model) == "" {
		model = runstore.UnknownModel
	}
	if u.ModelsServed == nil {
		u.ModelsServed = map[string]int64{}
	}
	u.ModelsServed[model] += tokens
}

func warnUnpriced(models map[string]bool) {
	names := make([]string, 0, len(models))
	for m := range models {
		if m == "" {
			m = "(unknown)"
		}
		names = append(names, m)
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)
	warnUsage("no list price for model %s; cost excludes its tokens", strings.Join(names, ", "))
}

// usageWindow bounds which requests belong to a run. Session ids and working directories decide
// membership; the window only keeps out requests made before or after the run in a session file
// that was resumed, or by a session opened later in the same directory (for example a judge).
type usageWindow struct{ start, end time.Time }

func (w usageWindow) before(ts time.Time) bool { return !ts.IsZero() && ts.Before(w.start) }
func (w usageWindow) after(ts time.Time) bool  { return !ts.IsZero() && ts.After(w.end) }

func modifiedSince(fp string, t time.Time) bool {
	st, err := os.Stat(fp)
	return err == nil && !st.ModTime().Before(t)
}

func isRunWorkDir(cwd string, workDirs []string) bool {
	if cwd == "" {
		return false
	}
	cwd = filepath.Clean(cwd)
	for _, d := range workDirs {
		if cwd == d {
			return true
		}
	}
	return false
}

// ---- Codex ----

type codexRollout struct {
	path      string
	id        string
	sessionID string
	parentID  string
	cwd       string
	started   time.Time
}

// readCodexRolloutMeta reads the rollout's own session_meta. A forked subagent rollout carries a
// second session_meta copied from its parent, so only the first one identifies the file.
func readCodexRolloutMeta(fp string) (codexRollout, bool) {
	f, err := os.Open(fp)
	if err != nil {
		return codexRollout{}, false
	}
	defer f.Close()
	sc := newJSONLScanner(f, fp)
	for sc.Scan() {
		var rec struct {
			Timestamp time.Time `json:"timestamp"`
			Type      string    `json:"type"`
			Payload   struct {
				ID        string          `json:"id"`
				SessionID string          `json:"session_id"`
				ParentID  string          `json:"parent_thread_id"`
				CWD       string          `json:"cwd"`
				Timestamp time.Time       `json:"timestamp"`
				Source    json.RawMessage `json:"source"` // a string, or an object for subagents
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "session_meta" {
			continue
		}
		p := rec.Payload
		r := codexRollout{path: fp, id: p.ID, sessionID: p.SessionID, parentID: p.ParentID, cwd: p.CWD, started: p.Timestamp}
		if r.started.IsZero() {
			r.started = rec.Timestamp
		}
		if r.parentID == "" {
			var src struct {
				Subagent struct {
					ThreadSpawn struct {
						ParentID string `json:"parent_thread_id"`
					} `json:"thread_spawn"`
				} `json:"subagent"`
			}
			_ = json.Unmarshal(p.Source, &src)
			r.parentID = src.Subagent.ThreadSpawn.ParentID
		}
		if r.parentID == "" && r.sessionID != r.id {
			r.parentID = r.sessionID // a root's session id is its own id
		}
		return r, true
	}
	return codexRollout{}, false
}

// findCodexRollouts returns the root rollouts opened in workDir during the run and every
// descendant linked to them by thread id. forked_from_id alone is not a link: a fork opened by a
// user is a separate session.
func findCodexRollouts(workDir string, startedAt, endedAt time.Time) (roots, children []codexRollout) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil
	}
	// Codex files rollouts under the local start date; one day either side covers clock zones.
	var all []codexRollout
	last := endedAt.Local().AddDate(0, 0, 1).Format("20060102")
	for d := startedAt.Local().AddDate(0, 0, -1); d.Format("20060102") <= last; d = d.AddDate(0, 0, 1) {
		files, _ := filepath.Glob(filepath.Join(home, ".codex", "sessions", d.Format("2006"), d.Format("01"), d.Format("02"), "*.jsonl"))
		for _, fp := range files {
			if !modifiedSince(fp, startedAt.Add(-10*time.Second)) {
				continue
			}
			if r, ok := readCodexRolloutMeta(fp); ok {
				all = append(all, r)
			}
		}
	}

	known := map[string]bool{}
	for _, r := range all {
		known[r.id] = true
	}
	workDirs := canonicalWorkDirs(workDir)
	included := map[string]bool{}
	taken := map[string]bool{}
	for _, r := range all {
		if !isRunWorkDir(r.cwd, workDirs) || r.started.After(endedAt) {
			continue
		}
		if r.parentID != "" {
			if known[r.parentID] {
				continue // reached through its parent below, or owned by a session outside the run
			}
			warnUsage("codex rollout %s has no parent rollout on disk; the run total may be incomplete", r.id)
		}
		roots = append(roots, r)
		taken[r.path] = true
		included[r.id] = r.id != ""
	}
	for grew := true; grew; {
		grew = false
		for _, r := range all {
			if taken[r.path] || r.parentID == "" || !(included[r.parentID] || included[r.sessionID]) {
				continue
			}
			children = append(children, r)
			taken[r.path] = true
			included[r.id] = r.id != ""
			grew = true
		}
	}
	return roots, children
}

type codexTokenCounts struct {
	Input      int64 `json:"input_tokens"` // includes Cached and CacheWrite
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Reasoning  int64 `json:"reasoning_output_tokens"`
}

func (a codexTokenCounts) minus(b codexTokenCounts) codexTokenCounts {
	pos := func(v int64) int64 { return max(v, 0) }
	return codexTokenCounts{pos(a.Input - b.Input), pos(a.Cached - b.Cached), pos(a.CacheWrite - b.CacheWrite), pos(a.Output - b.Output), pos(a.Reasoning - b.Reasoning)}
}

func (a codexTokenCounts) size() int64 { return a.Input + a.Output }

type codexTokenEvent struct {
	served  string // the model the log names, or ""
	ts      time.Time
	model   string
	total   codexTokenCounts
	last    *codexTokenCounts
	preTurn bool // written before the rollout's first own turn
}

// readCodexTokenEvents returns the token_count events of one rollout, oldest first.
func readCodexTokenEvents(fp, fallbackModel string) []codexTokenEvent {
	f, err := os.Open(fp)
	if err != nil {
		warnUsage("cannot read codex rollout, totals are incomplete: %v", err)
		return nil
	}
	defer f.Close()
	var events []codexTokenEvent
	model := fallbackModel
	served := ""
	turnStarted := false
	sc := newJSONLScanner(f, fp)
	for sc.Scan() {
		var rec struct {
			Timestamp time.Time `json:"timestamp"`
			Type      string    `json:"type"`
			Payload   struct {
				Type  string `json:"type"`
				Model string `json:"model"`
				Info  *struct {
					Total *codexTokenCounts `json:"total_token_usage"`
					Last  *codexTokenCounts `json:"last_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		switch {
		case rec.Type == "turn_context" && rec.Payload.Model != "":
			model = rec.Payload.Model
			served = rec.Payload.Model
		case rec.Type == "event_msg" && rec.Payload.Type == "task_started":
			turnStarted = true
		case rec.Type == "event_msg" && rec.Payload.Type == "token_count" && rec.Payload.Info != nil && rec.Payload.Info.Total != nil:
			events = append(events, codexTokenEvent{
				ts: rec.Timestamp, model: model, preTurn: !turnStarted,
				total: *rec.Payload.Info.Total, last: rec.Payload.Info.Last,
				served: served,
			})
		}
	}
	if !turnStarted { // log format without turn markers: nothing can be called pre-turn
		for i := range events {
			events[i].preTurn = false
		}
	}
	return events
}

// parseCodexSessionUsage sums what each rollout of the run spent itself. total_token_usage is
// cumulative per rollout and never includes other rollouts, but a rollout can open with a total
// inherited from an earlier one, so spending is counted as increases over that baseline.
// A local run is only counted, not priced.
func parseCodexSessionUsage(workDir, fallbackModel string, startedAt, endedAt time.Time, local bool) *runstore.UsageInfo {
	roots, children := findCodexRollouts(workDir, startedAt, endedAt)
	win := usageWindow{startedAt.Add(-10 * time.Second), endedAt.Add(30 * time.Second)}
	var out runstore.UsageInfo
	var cost float64
	unpriced := map[string]bool{}
	for _, r := range append(roots, children...) {
		var prev codexTokenCounts
		hasPrev := false
		for _, ev := range readCodexTokenEvents(r.path, fallbackModel) {
			if win.after(ev.ts) {
				break
			}
			if ev.preTurn || win.before(ev.ts) {
				prev, hasPrev = ev.total, true
				continue
			}
			if !hasPrev || ev.total.size() < prev.size() {
				// First own request, or a restarted counter: anything in the total beyond this
				// request was spent elsewhere.
				prev = codexTokenCounts{}
				if ev.last != nil {
					prev = ev.total.minus(*ev.last)
				}
				hasPrev = true
			}
			d := ev.total.minus(prev)
			prev = ev.total
			if d == (codexTokenCounts{}) {
				continue // the same total restated
			}
			fresh := d.Input - d.Cached
			if fresh < 0 {
				fresh = d.Input
			}
			out.InputTokens += fresh
			out.CachedInputTokens += d.Cached
			out.OutputTokens += d.Output
			out.ReasoningTokens += d.Reasoning
			addServed(&out, ev.served, fresh+d.Cached+d.Output)
			ctxIn := d.Input
			if ev.last != nil && ev.last.Input > 0 {
				ctxIn = ev.last.Input
			}
			write := min(d.CacheWrite, fresh)
			if local {
				continue
			}
			if c, ok := requestCostUSD(ev.model, ctxIn, requestTokens{in: fresh - write, cacheRead: d.Cached, cacheWrite: write, out: d.Output}); ok {
				cost += c
			} else if d.size() > 0 {
				unpriced[ev.model] = true
			}
		}
	}
	return finishTableUsage(out, cost, unpriced)
}

// finishTableUsage completes the usage of a harness that never reports a cost itself.
func finishTableUsage(out runstore.UsageInfo, cost float64, unpriced map[string]bool) *runstore.UsageInfo {
	out.TotalTokens = out.InputTokens + out.CachedInputTokens + out.OutputTokens
	if out.TotalTokens == 0 {
		return nil
	}
	warnUnpriced(unpriced)
	if cost > 0 {
		out.CostUSD = round5(cost)
		out.CostSource = "pricing_table"
	}
	out.CostCoverage = costCoverage(unpriced)
	return &out
}

// costCoverage marks a cost that leaves out the tokens of unpriced models.
func costCoverage(unpriced map[string]bool) string {
	if len(unpriced) > 0 {
		return "partial"
	}
	return ""
}

// ---- Claude Code ----

// encodeClaudeDir matches Claude Code's project directory naming: every character outside
// [A-Za-z0-9] becomes '-'.
func encodeClaudeDir(workDir string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, filepath.Clean(workDir))
}

// claudeSessionStart returns the directory and time a session was started in. Later records carry
// the shell's current directory, which moves when the agent changes directory.
func claudeSessionStart(fp string) (cwd string, began time.Time) {
	f, err := os.Open(fp)
	if err != nil {
		return "", time.Time{}
	}
	defer f.Close()
	sc := newJSONLScanner(f, fp)
	for (cwd == "" || began.IsZero()) && sc.Scan() {
		var rec struct {
			CWD       string    `json:"cwd"`
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		if cwd == "" {
			cwd = rec.CWD
		}
		if began.IsZero() {
			began = rec.Timestamp
		}
	}
	return cwd, began
}

// findClaudeSessions returns the top-level session logs started in workDir before the run ended.
func findClaudeSessions(workDir string, startedAt, endedAt time.Time) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	projects := filepath.Join(home, ".claude", "projects")
	workDirs := canonicalWorkDirs(workDir)
	seen := map[string]bool{} // a symlink and its target can share one encoded directory
	find := func(dirPattern string) (out []string) {
		files, _ := filepath.Glob(filepath.Join(projects, dirPattern, "*.jsonl"))
		for _, fp := range files {
			if seen[fp] || !modifiedSince(fp, startedAt.Add(-5*time.Second)) {
				continue
			}
			seen[fp] = true
			if cwd, began := claudeSessionStart(fp); isRunWorkDir(cwd, workDirs) && !began.After(endedAt) {
				out = append(out, fp)
			}
		}
		return out
	}
	var sessions []string
	for _, d := range workDirs {
		sessions = append(sessions, find(encodeClaudeDir(d))...)
	}
	if len(sessions) == 0 { // other project directory naming; the cwd check above still decides
		sessions = find("*" + encodeClaudeDir(filepath.Base(workDir)) + "*")
	}
	return sessions
}

// claudeSubagentLogs returns every log under <session>/subagents, including nested directories.
func claudeSubagentLogs(session string) []string {
	var out []string
	root := filepath.Join(strings.TrimSuffix(session, ".jsonl"), "subagents")
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				warnUsage("cannot read claude subagent logs, totals are incomplete: %v", err)
			}
			return nil
		}
		if d.Type().IsRegular() && strings.HasSuffix(p, ".jsonl") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// parseClaudeSessionUsage counts each API response of the run once, by message id, across the
// session log and its subagent logs. One response spans several records, and a forked subagent or
// session starts with a copy of its parent's records, so ids repeat within and between files.
// A local run is not priced from the table.
func parseClaudeSessionUsage(workDir string, startedAt, endedAt time.Time, local bool) *runstore.UsageInfo {
	win := usageWindow{startedAt.Add(-5 * time.Second), endedAt.Add(15 * time.Second)}
	type msgUsage struct {
		in, cacheRead, cacheCreate, out int64
		cacheCreate1h                   int64 // part of cacheCreate
		model, session                  string
		cost                            float64
	}
	byMsg := map[string]msgUsage{}
	reported := map[string]float64{} // harness-reported total per session, covering its messages
	anon := 0

	for _, session := range findClaudeSessions(workDir, startedAt, endedAt) {
		for _, fp := range append([]string{session}, claudeSubagentLogs(session)...) {
			f, err := os.Open(fp)
			if err != nil {
				warnUsage("cannot read claude session log, totals are incomplete: %v", err)
				continue
			}
			sc := newJSONLScanner(f, fp)
			for sc.Scan() {
				var rec struct {
					Type         string    `json:"type"`
					Timestamp    time.Time `json:"timestamp"`
					CostUSD      float64   `json:"costUSD"`
					TotalCostUSD float64   `json:"total_cost_usd"`
					Message      struct {
						ID    string `json:"id"`
						Model string `json:"model"`
						Usage struct {
							InputTokens              int64 `json:"input_tokens"`
							CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
							CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
							OutputTokens             int64 `json:"output_tokens"`
							CacheCreation            struct {
								OneHour int64 `json:"ephemeral_1h_input_tokens"`
							} `json:"cache_creation"`
						} `json:"usage"`
					} `json:"message"`
				}
				if json.Unmarshal(sc.Bytes(), &rec) != nil || win.before(rec.Timestamp) || win.after(rec.Timestamp) {
					continue
				}
				reported[session] = max(reported[session], rec.TotalCostUSD)
				u := rec.Message.Usage
				if rec.Type != "assistant" || (u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadInputTokens == 0 && u.CacheCreationInputTokens == 0) {
					continue
				}
				key := rec.Message.ID
				if key == "" {
					anon++
					key = fmt.Sprintf("anon:%d", anon)
				}
				cur, dup := byMsg[key]
				if !dup {
					cur.session = session
				}
				// Early or copied records of a response carry partial usage; keep the fullest.
				oneHour := min(max(u.CacheCreation.OneHour, 0), u.CacheCreationInputTokens)
				if u.CacheCreationInputTokens == cur.cacheCreate { // copies can lack the breakdown
					oneHour = max(oneHour, cur.cacheCreate1h)
				}
				in, curIn := u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens, cur.in+cur.cacheCreate+cur.cacheRead
				if u.OutputTokens > cur.out || (u.OutputTokens == cur.out && in >= curIn) {
					cur.in, cur.cacheCreate, cur.cacheRead, cur.out = u.InputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens, u.OutputTokens
					cur.cacheCreate1h = oneHour
					if rec.Message.Model != "" {
						cur.model = rec.Message.Model
					}
				}
				cur.cost = max(cur.cost, rec.CostUSD)
				byMsg[key] = cur
			}
			_ = f.Close()
		}
	}
	var out runstore.UsageInfo
	var harnessCost, tableCost float64
	for _, c := range reported {
		harnessCost += c
	}
	if len(byMsg) == 0 && harnessCost == 0 {
		return nil
	}
	unpriced := map[string]bool{}
	for _, mu := range byMsg {
		out.InputTokens += mu.in + mu.cacheCreate
		out.CachedInputTokens += mu.cacheRead
		out.OutputTokens += mu.out
		addServed(&out, mu.model, mu.in+mu.cacheCreate+mu.cacheRead+mu.out)
		if local || reported[mu.session] > 0 {
			continue
		}
		if mu.cost > 0 {
			harnessCost += mu.cost
			continue
		}
		// Each response is priced at its own model: subagents may run on another one.
		t := requestTokens{in: mu.in, cacheRead: mu.cacheRead, cacheWrite: mu.cacheCreate - mu.cacheCreate1h, cacheWrite1h: mu.cacheCreate1h, out: mu.out}
		if c, ok := requestCostUSD(mu.model, t.prompt(), t); ok {
			tableCost += c
		} else {
			unpriced[mu.model] = true
		}
	}
	warnUnpriced(unpriced)
	out.TotalTokens = out.InputTokens + out.CachedInputTokens + out.OutputTokens
	if out.CostUSD = harnessCost + tableCost; tableCost > 0 {
		out.CostSource = "pricing_table"
	} else if harnessCost > 0 {
		out.CostSource = "harness"
	}
	out.CostCoverage = costCoverage(unpriced)
	return &out
}

// ---- Antigravity (agy) ----

// agySubagentCreated matches the tool result agy writes when a subagent conversation is created.
// Anchoring it to the start of the result keeps out file contents that merely quote one.
var (
	agySubagentCreated = regexp.MustCompile(`^(?:(?:Created|Completed) At: [^\n]*\n)*\s*Created the following subagent`)
	agyConversationID  = regexp.MustCompile(`"conversationId"\s*:\s*"([0-9A-Za-z-]+)"`)
)

type agyRecord struct {
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	CreatedAt       time.Time       `json:"created_at"`
	Content         string          `json:"content"`
	ToolCalls       json.RawMessage `json:"tool_calls"`
	Model           string          `json:"model"`
	InputTokens     int64           `json:"input_tokens"`
	CacheReadTokens int64           `json:"cache_read_tokens"`
	OutputTokens    int64           `json:"output_tokens"`
	ThinkingTokens  int64           `json:"thinking_tokens"`
}

func scanAgyTranscript(fp string, visit func(agyRecord) (more bool)) error {
	f, err := os.Open(fp)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := newJSONLScanner(f, fp)
	for sc.Scan() {
		var rec agyRecord
		if json.Unmarshal(sc.Bytes(), &rec) == nil && !visit(rec) {
			break
		}
	}
	return nil
}

// workDirPattern matches any of dirs in JSON text as a whole path or a parent directory, not as
// part of a longer path.
func workDirPattern(dirs []string) *regexp.Regexp {
	quoted := make([]string, len(dirs))
	for i, d := range dirs {
		quoted[i] = regexp.QuoteMeta(filepath.ToSlash(d))
	}
	return regexp.MustCompile(`(?:^|://|\\[nt]|[^\w./~-])(?:` + strings.Join(quoted, "|") + `)(?:$|[^\w.~-])`)
}

// findAgyRoot returns the transcript of the conversation agy opened for this run, or "".
// Transcripts do not record their workspace, so the root is the first user-started conversation
// that began during the run and whose own tool calls act inside workDir. Text that only mentions
// the path does not count: supervising and judging conversations do that too.
func findAgyRoot(workDir string, startedAt, endedAt time.Time) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	inWorkDir := workDirPattern(canonicalWorkDirs(workDir))
	earliest := startedAt.Truncate(time.Second) // created_at has one-second precision
	best := ""
	var bestStart time.Time
	matches := 0
	for _, app := range []string{"antigravity-cli", "antigravity"} {
		files, _ := filepath.Glob(filepath.Join(home, ".gemini", app, "brain", "*", ".system_generated", "logs", "transcript.jsonl"))
		for _, fp := range files {
			if !modifiedSince(fp, startedAt.Add(-10*time.Second)) {
				continue
			}
			var began time.Time
			first, acts := true, false
			_ = scanAgyTranscript(fp, func(rec agyRecord) bool {
				if first {
					first = false
					began = rec.CreatedAt
					return rec.Source == "USER_EXPLICIT" && !began.Before(earliest) && !began.After(endedAt)
				}
				if rec.CreatedAt.After(endedAt) {
					return false
				}
				acts = rec.Source == "MODEL" && inWorkDir.Match(rec.ToolCalls)
				return !acts
			})
			if !acts {
				continue
			}
			matches++
			if best == "" || began.Before(bestStart) {
				best, bestStart = fp, began
			}
		}
	}
	if matches > 1 {
		warnUsage("%d agy conversations started during the run and worked in its workspace; counting the first and its subagents", matches)
	}
	return best
}

// parseAgySessionUsage sums the per-request token rows of the run's root conversation and of
// every subagent conversation reachable from it through the ids agy records at creation.
// A local run is only counted, not priced.
func parseAgySessionUsage(workDir, fallbackModel string, startedAt, endedAt time.Time, local bool) *runstore.UsageInfo {
	root := findAgyRoot(workDir, startedAt, endedAt)
	if root == "" {
		return nil
	}
	win := usageWindow{startedAt.Add(-10 * time.Second), endedAt.Add(30 * time.Second)}
	logPath := filepath.Join(".system_generated", "logs", "transcript.jsonl")
	brain := filepath.Dir(strings.TrimSuffix(root, string(filepath.Separator)+logPath))

	var out runstore.UsageInfo
	var cost float64
	unpriced := map[string]bool{}
	seen := map[string]bool{root: true}
	for queue := []string{root}; len(queue) > 0; queue = queue[1:] {
		err := scanAgyTranscript(queue[0], func(rec agyRecord) bool {
			if win.before(rec.CreatedAt) || win.after(rec.CreatedAt) {
				return true
			}
			if rec.Source == "MODEL" && rec.Type == "GENERIC" && agySubagentCreated.MatchString(rec.Content) {
				for _, m := range agyConversationID.FindAllStringSubmatch(rec.Content, -1) {
					if child := filepath.Join(brain, m[1], logPath); !seen[child] {
						seen[child] = true
						queue = append(queue, child)
					}
				}
			}
			if rec.InputTokens == 0 && rec.CacheReadTokens == 0 && rec.OutputTokens == 0 {
				return true
			}
			out.InputTokens += rec.InputTokens
			out.CachedInputTokens += rec.CacheReadTokens
			out.OutputTokens += rec.OutputTokens
			out.ReasoningTokens += rec.ThinkingTokens
			addServed(&out, rec.Model, rec.InputTokens+rec.CacheReadTokens+rec.OutputTokens)
			if local {
				return true
			}
			model := rec.Model
			if model == "" {
				model = fallbackModel
			}
			t := requestTokens{in: rec.InputTokens, cacheRead: rec.CacheReadTokens, out: rec.OutputTokens}
			if c, ok := requestCostUSD(model, t.prompt(), t); ok {
				cost += c
			} else {
				unpriced[model] = true
			}
			return true
		})
		if err != nil {
			warnUsage("cannot read agy transcript, totals are incomplete: %v", err)
		}
	}
	return finishTableUsage(out, cost, unpriced)
}
