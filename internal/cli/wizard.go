package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/huh/spinner"
	"github.com/charmbracelet/lipgloss"

	"github.com/automagik-si/realism-bench/v2/internal/client"
	"github.com/automagik-si/realism-bench/v2/internal/config"
	"github.com/automagik-si/realism-bench/v2/internal/eval"
	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/judge"
	"github.com/automagik-si/realism-bench/v2/internal/runner"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/sandbox"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

var (
	styleBrand = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#0B1120")).
			Background(lipgloss.Color("#F59E0B")).
			Padding(0, 1)

	styleTitle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#F8FAFC"))

	styleMuted = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8"))

	styleAccent = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8"))

	stylePass = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#052E16")).
			Background(lipgloss.Color("#4ADE80")).
			Padding(0, 1)

	styleFail = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#450A0A")).
			Background(lipgloss.Color("#F87171")).
			Padding(0, 1)

	styleCard = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#334155")).
			Padding(0, 2).
			MarginTop(1).
			MarginBottom(1)

	styleHeaderCard = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#F59E0B")).
			Padding(0, 2).
			MarginTop(1).
			MarginBottom(1)
)

func wizardTheme() *huh.Theme {
	t := huh.ThemeCharm()
	amber := lipgloss.Color("#F59E0B")
	cyan := lipgloss.Color("#38BDF8")
	slate := lipgloss.Color("#94A3B8")
	white := lipgloss.Color("#F8FAFC")

	t.Focused.Base = t.Focused.Base.BorderForeground(amber)
	t.Focused.Title = t.Focused.Title.Foreground(amber).Bold(true)
	t.Focused.Description = t.Focused.Description.Foreground(slate)
	t.Focused.SelectSelector = lipgloss.NewStyle().Foreground(amber).Bold(true).SetString("▸ ")
	t.Focused.SelectedOption = t.Focused.SelectedOption.Foreground(white).Bold(true)
	t.Focused.UnselectedOption = t.Focused.UnselectedOption.Foreground(slate)
	t.Focused.TextInput.Cursor = t.Focused.TextInput.Cursor.Foreground(cyan)
	t.Focused.TextInput.Prompt = t.Focused.TextInput.Prompt.Foreground(amber)
	t.Focused.FocusedButton = t.Focused.FocusedButton.Background(amber).Foreground(lipgloss.Color("#0B1120")).Bold(true)
	return t
}

func wizardKeyMap() *huh.KeyMap {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(
		key.WithKeys("ctrl+c"),
		key.WithHelp("ctrl+c", "quit"),
	)
	return km
}

func runForm(ctx context.Context, groups ...*huh.Group) error {
	return huh.NewForm(groups...).
		WithTheme(wizardTheme()).
		WithKeyMap(wizardKeyMap()).
		RunWithContext(ctx)
}

func renderBanner() {
	line1 := styleBrand.Render("REALISM MARK v2.0") + "  " + styleTitle.Render("Zero-Asset Procedural 3D Video Benchmark")
	line2 := styleMuted.Render("↑/↓ navigate · / filter · enter select · ctrl+c cancel")
	fmt.Println(styleHeaderCard.Render(line1 + "\n" + line2))
}

func runWizard(ctx context.Context, binName string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	store, err := runstore.OpenDefault()
	if err != nil {
		return err
	}

	renderBanner()

	taskList, _ := tasks.List()
	taskOpts := make([]huh.Option[string], 0, len(taskList)+2)
	var v1SceneIDs []string
	for _, t := range taskList {
		if t.IsScene() {
			v1SceneIDs = append(v1SceneIDs, t.ID)
		}
	}
	sort.SliceStable(v1SceneIDs, func(i, j int) bool {
		return canonicalSceneOrder(v1SceneIDs[i]) < canonicalSceneOrder(v1SceneIDs[j])
	})
	if len(v1SceneIDs) > 1 {
		taskOpts = append(taskOpts, huh.NewOption(
			fmt.Sprintf("[%-6s] %-16s %s", "SUITE", "all v2.0 (5)", styleMuted.Render("Parallel Swarm Edition (5 concurrent scenes + subagent delegation)")),
			"__all_v2__",
		))
		taskOpts = append(taskOpts, huh.NewOption(
			fmt.Sprintf("[%-6s] %-16s %s", "SUITE", "all v1.0 (5)", styleMuted.Render("Baseline Edition (5 parallel scenes · R1-C2 · GPU lock)")),
			"__all_v1__",
		))
	}
	for _, t := range taskList {
		tag := "APP"
		if t.Scene != nil {
			switch t.Scene.Tier {
			case "anchored":
				tag = "TIER R"
			case "cinema":
				tag = "TIER C"
			default:
				tag = strings.ToUpper(t.Scene.Tier)
			}
		}
		summary := t.Summary
		if len(summary) > 58 {
			summary = summary[:55] + "..."
		}
		label := fmt.Sprintf("[%-6s] %-16s %s", tag, t.ID, styleMuted.Render(summary))
		taskOpts = append(taskOpts, huh.NewOption(label, t.ID))
	}
	taskOpts = append(taskOpts, huh.NewOption(fmt.Sprintf("[%-6s] %-16s %s", "CUSTOM", "prompt.md", styleMuted.Render("Load your own PROMPT.md file")), "__custom__"))

	selectedTaskID := ""
	if len(taskList) > 0 {
		selectedTaskID = taskList[0].ID
	}

	detected := harness.Detect()
	harnessOpts := make([]huh.Option[string], 0, len(detected)+2)
	defaultHarness := ""
	for _, h := range detected {
		if h.Installed {
			if defaultHarness == "" {
				defaultHarness = h.ID
			}
			meta := h.Path
			if h.Version != "" {
				meta = h.Version
			}
			label := fmt.Sprintf("%-10s  %s", h.ID, styleMuted.Render(meta))
			harnessOpts = append(harnessOpts, huh.NewOption(label, h.ID))
		}
	}
	harnessOpts = append(harnessOpts,
		huh.NewOption(fmt.Sprintf("%-10s  %s", "custom", styleMuted.Render("Run any CLI command template")), "custom"),
		huh.NewOption(fmt.Sprintf("%-10s  %s", "manual", styleMuted.Render("Create starter workspace and edit in your IDE")), "manual"),
	)
	if cfg.DefaultHarness != "" {
		for _, o := range harnessOpts {
			if o.Value == cfg.DefaultHarness {
				defaultHarness = cfg.DefaultHarness
				break
			}
		}
	}
	if defaultHarness == "" {
		defaultHarness = "custom"
	}
	selectedHarness := defaultHarness

	if err := runForm(ctx,
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("Choose a Realism-Bench v1.0 scene").
				Description("Tier R = 10s @ 30fps reality-anchored · Tier C = 16-45s @ 24fps cinema").
				Options(taskOpts...).
				Value(&selectedTaskID),
		),
		huh.NewGroup(
			huh.NewSelect[string]().
				Title("Choose an agent harness").
				Description("Auto-detected coding agents on your PATH").
				Options(harnessOpts...).
				Value(&selectedHarness),
		),
	); err != nil {
		return err
	}

	var chosenTasks []tasks.Task
	chosenSuiteVer := tasks.DefaultSuiteVersion
	if selectedTaskID == "__all_v2__" || selectedTaskID == "__all_v1__" {
		if selectedTaskID == "__all_v2__" {
			chosenSuiteVer = tasks.SuiteVersionV2
		}
		for _, id := range v1SceneIDs {
			if t, lerr := tasks.LoadForSuite(id, chosenSuiteVer); lerr == nil {
				chosenTasks = append(chosenTasks, t)
			}
		}
		if len(chosenTasks) == 0 {
			return fmt.Errorf("no v%s scenes found", chosenSuiteVer)
		}
	} else if selectedTaskID == "__custom__" {
		var promptPath string
		if err := runForm(ctx, huh.NewGroup(
			huh.NewInput().
				Title("Path to PROMPT.md").
				Placeholder("./my-scene/PROMPT.md").
				Value(&promptPath),
		)); err != nil {
			return err
		}
		ct, err := tasks.Load(strings.TrimSpace(promptPath))
		if err != nil {
			return err
		}
		chosenTasks = []tasks.Task{ct}
	} else {
		ct, err := tasks.Load(selectedTaskID)
		if err != nil {
			return err
		}
		chosenTasks = []tasks.Task{ct}
	}

	var customCmd string
	if selectedHarness == "custom" {
		if err := runForm(ctx, huh.NewGroup(
			huh.NewInput().
				Title("Custom command template").
				Description("Use {prompt} or {prompt_file} as placeholders").
				Placeholder("my-agent --prompt {prompt}").
				Value(&customCmd),
		)); err != nil {
			return err
		}
	}

	var model, profile, effort string
	if selectedHarness != "manual" {
		var liveModels []harness.ModelOption
		if selectedHarness != "custom" {
			_ = spinner.New().
				Title(fmt.Sprintf("Discovering available models from %s…", selectedHarness)).
				Context(ctx).
				Action(func() {
					liveModels = harness.DetectModels(ctx, selectedHarness)
				}).
				Run()
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}

		var chosenOpt *harness.ModelOption
		if len(liveModels) > 0 {
			modelOpts := make([]huh.Option[string], 0, len(liveModels)+2)
			modelOpts = append(modelOpts, huh.NewOption("Harness default", ""))
			byKey := make(map[string]harness.ModelOption, len(liveModels))
			for _, m := range liveModels {
				k := m.Profile + "\x00" + m.ID
				byKey[k] = m
				modelOpts = append(modelOpts, huh.NewOption(m.Label, k))
			}
			modelOpts = append(modelOpts, huh.NewOption("Custom model ID…", "__custom_model__"))

			pick := ""
			if cfg.DefaultModel != "" {
				for _, o := range modelOpts {
					if opt, ok := byKey[o.Value]; ok && opt.ID == cfg.DefaultModel {
						pick = o.Value
						break
					}
				}
			}

			modelHeight := len(modelOpts) + 2
			if modelHeight > 14 {
				modelHeight = 14
			}

			title := fmt.Sprintf("Choose a model (%s)", selectedHarness)
			if selectedHarness == "dsh" {
				title = "Choose a DSH profile"
			}
			if err := runForm(ctx, huh.NewGroup(
				huh.NewSelect[string]().
					Title(title).
					Description("↑/↓ navigate · / to filter").
					Height(modelHeight).
					Options(modelOpts...).
					Value(&pick),
			)); err != nil {
				return err
			}
			if pick == "__custom_model__" {
				if err := runForm(ctx, huh.NewGroup(
					huh.NewInput().
						Title("Model ID").
						Placeholder("Enter model ID for "+selectedHarness).
						Value(&model),
				)); err != nil {
					return err
				}
			} else if opt, ok := byKey[pick]; ok {
				model = opt.ID
				profile = opt.Profile
				optCopy := opt
				chosenOpt = &optCopy
			}
		} else {
			if err := runForm(ctx, huh.NewGroup(
				huh.NewInput().
					Title("Model").
					Description("Leave blank to use the harness default").
					Placeholder("default").
					Value(&model),
			)); err != nil {
				return err
			}
		}

		if selectedHarness != "dsh" {
			effList := harness.DefaultEfforts(selectedHarness)
			if chosenOpt != nil && len(chosenOpt.Efforts) > 0 {
				effList = chosenOpt.Efforts
			}
			if len(effList) > 0 {
				effortOpts := make([]huh.Option[string], 0, len(effList)+1)
				effortOpts = append(effortOpts, huh.NewOption("Default (harness / model default)", ""))
				for _, e := range effList {
					effortOpts = append(effortOpts, huh.NewOption(e, e))
				}
				if err := runForm(ctx, huh.NewGroup(
					huh.NewSelect[string]().
						Title("Reasoning effort").
						Description("↑/↓ navigate · Enter to select").
						Options(effortOpts...).
						Value(&effort),
				)); err != nil {
					return err
				}
			}
		}
	}
	model = strings.TrimSpace(model)
	profile = strings.TrimSpace(profile)
	effort = strings.TrimSpace(effort)

	cfg.DefaultHarness = selectedHarness
	if model != "" {
		cfg.DefaultModel = model
	}
	_ = config.Save(cfg)

	displayModel := emptyDash(model)
	if displayModel == "-" {
		displayModel = "default"
	}
	displayEffort := emptyDash(effort)
	if displayEffort == "-" {
		displayEffort = "default"
	}
	harnessDisplay := selectedHarness
	if profile != "" {
		harnessDisplay = fmt.Sprintf("%s (profile: %s)", selectedHarness, profile)
	}
	if selectedHarness != "manual" {
		// Fail once here rather than in every pane.
		mode, err := sandbox.ParseMode("")
		if err == nil {
			_, err = sandbox.Resolve(mode)
		}
		if err != nil {
			return err
		}
	}
	if len(chosenTasks) > 1 {
		launchMode := "interactive"
		if selectedHarness != "manual" && selectedHarness != "custom" {
			if err := runForm(ctx, huh.NewGroup(
				huh.NewSelect[string]().
					Title("How should the 5 parallel panes run?").
					Description("Each scene gets its own isolated pane & session; Chrome GPU evals serialize via eval.lock").
					Options(
						huh.NewOption("5 parallel panes · interactive TUI   (watch & steer each agent live)", "interactive"),
						huh.NewOption("5 parallel panes · unattended (-p)   (hands-free: auto-exit -> eval -> cloud submit)", "headless"),
					).
					Value(&launchMode),
			)); err != nil {
				return err
			}
		}
		sceneIDs := make([]string, 0, len(chosenTasks))
		for _, t := range chosenTasks {
			sceneIDs = append(sceneIDs, t.ID)
		}
		paneOpts := SuitePaneOpts{
			SuiteVersion: chosenSuiteVer,
			Concurrency:  len(sceneIDs),
			Harness:      selectedHarness,
			Profile:      profile,
			Model:        model,
			Effort:       effort,
			User:         cfg.User,
			CustomCmd:    strings.TrimSpace(customCmd),
			Yolo:         true,
			Headless:     launchMode == "headless",
			Spawner:      "auto",
		}
		if paneOpts.Headless {
			if _, derr := detectPaneSpawner(paneOpts.Spawner); derr != nil {
				return RunHeadlessParallelSuite(ctx, sceneIDs, paneOpts)
			}
		}
		return SpawnParallelPanes(paneOpts, BuildPaneJobs(sceneIDs, paneOpts))
	}

	chosenTask := chosenTasks[0]
	summaryLines := []string{
		fmt.Sprintf("%s  %s  %s", styleMuted.Render("Scene    "), styleTitle.Render(chosenTask.ID), styleMuted.Render("(suite v"+chosenTask.SuiteVersion+")")),
		fmt.Sprintf("%s  %s", styleMuted.Render("Harness  "), styleAccent.Render(harnessDisplay)),
		fmt.Sprintf("%s  %s", styleMuted.Render("Model    "), styleTitle.Render(displayModel)),
		fmt.Sprintf("%s  %s", styleMuted.Render("Effort   "), styleTitle.Render(displayEffort)),
		fmt.Sprintf("%s  %s", styleMuted.Render("Perms    "), styleMuted.Render("auto-approve (isolated workspace)")),
		fmt.Sprintf("%s  %s", styleMuted.Render("Workspace"), styleMuted.Render(fmt.Sprintf("~/.realism-bench/runs/%s/.../workspace", chosenTask.ID))),
	}
	fmt.Println(styleCard.Render(strings.Join(summaryLines, "\n")))

	bundle, err := runner.Execute(ctx, store, runner.RunRequest{
		Task:      chosenTask,
		User:      cfg.User,
		Harness:   selectedHarness,
		Profile:   profile,
		Model:     model,
		Effort:    effort,
		Yolo:      true,
		CustomCmd: strings.TrimSpace(customCmd),
	})
	if err != nil {
		return err
	}

	// Absorb any trailing Ctrl+C from exiting interactive TUIs (Codex / Claude / OMP / DSH)
	// before running automatic evaluation directly on stdout (no Bubbletea spinner stdin hijack!).
	sigDrain := make(chan os.Signal, 4)
	signal.Notify(sigDrain, os.Interrupt)
	time.Sleep(350 * time.Millisecond)
	signal.Stop(sigDrain)

	if !runner.HasWorkspaceChanges(filepath.Join(bundle.Dir, "workspace")) {
		fmt.Printf("\n%s  Agent exited (code %d, %.1fs) without modifying the starter scene — skipping eval & cloud submit.\n",
			styleFail.Render("SKIP"), bundle.Meta.ExitCode, bundle.Meta.WallSeconds)
		return fmt.Errorf("agent exited without modifying starter workspace (exit %d)", bundle.Meta.ExitCode)
	}

	fmt.Printf("\n▶ Agent finished (%s · %.1fs · %d files · %d LOC) — starting automatic evaluation…\n",
		bundle.Meta.ID, bundle.Meta.WallSeconds, bundle.Meta.FilesChanged, bundle.Meta.SourceLOC)

	evalCtx, evalCancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	ev, evErr := eval.Run(evalCtx, store, bundle.Meta.ID, eval.Options{
		OnProgress: func(msg string) {
			fmt.Printf("  %s %s\n", styleAccent.Render("•"), msg)
		},
	})
	if err := finishEval(evalCtx, evalCancel); err != nil {
		return err
	}

	if evErr != nil {
		fmt.Printf("\n%s  Eval error: %v\n", styleFail.Render("WARN"), evErr)
	} else {
		bundle.Eval = &ev
		renderEvalCard(bundle.Meta, ev)

		// Auto-submit to cloud when configured with a token and eval passed
		if strings.TrimSpace(cfg.CloudURL) != "" && strings.TrimSpace(cfg.CloudToken) != "" {
			if bundle.Eval == nil || !bundle.Eval.Passed {
				fmt.Printf("SKIP auto-submit: run did not pass eval (%s)\n", runLabel(bundle.Meta))
			} else {
				fmt.Printf("▶ Auto-submitting %s to %s…\n", runLabel(bundle.Meta), cfg.CloudURL)
				subRes, subErr := client.Submit(cfg.CloudURL, cfg.CloudToken, bundle)
				if subErr != nil {
					fmt.Printf("%s  Auto-submit failed: %v\n", styleFail.Render("WARN"), subErr)
				} else {
					bundle.Meta.SubmittedURL = subRes.URL
					_ = store.SaveMeta(bundle.Dir, bundle.Meta)
					fmt.Println(styleCard.Render(fmt.Sprintf("%s  Submitted to cloud\n%s",
						stylePass.Render("LIVE"),
						styleAccent.Render(subRes.URL))))
				}
			}
		}
	}

	for {
		action := "view"
		submitLabel := fmt.Sprintf("Submit run + video to cloud           (%s)", cfg.CloudURL)
		if bundle.Meta.SubmittedURL != "" {
			submitLabel = fmt.Sprintf("Re-submit run + video to cloud        (%s)", cfg.CloudURL)
		}
		if err := runForm(ctx, huh.NewGroup(
			huh.NewSelect[string]().
				Title("What next?").
				Options(
					huh.NewOption("Open Reality Test, Arena & Leaderboard ("+binName+" view)", "view"),
					huh.NewOption("Run independent agent rubric judge    ("+binName+" judge)", "judge"),
					huh.NewOption(submitLabel, "submit"),
					huh.NewOption("Done (exit)", "done"),
				).
				Value(&action),
		)); err != nil {
			return err
		}

		switch action {
		case "view":
			srvCtx, srvCancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer srvCancel()
			return cmdServe(srvCtx, binName, nil, true)
		case "judge":
			jh, jerr := pickJudgeHarnessInteractive(ctx)
			if jerr != nil {
				if jerr == huh.ErrUserAborted {
					continue
				}
				fmt.Printf("%s  %v\n", styleFail.Render("WARN"), jerr)
				continue
			}
			var jm string
			jd := wizardJudgeDefaultsFor(jh)
			je := jd.effort
			if ferr := runForm(ctx, huh.NewGroup(
				huh.NewInput().
					Title("Judge model").
					Description(jd.description).
					Placeholder(jd.placeholder).
					Value(&jm),
			)); ferr != nil {
				if errors.Is(ferr, huh.ErrUserAborted) {
					continue
				}
				return ferr
			}
			jr, err := judge.Run(ctx, store, judge.Request{
				RunID:        bundle.Meta.ID,
				JudgeHarness: jh,
				JudgeModel:   strings.TrimSpace(jm),
				Effort:       je,
				Yolo:         true,
			})
			if err != nil {
				fmt.Printf("%s  Judge error: %v\n", styleFail.Render("WARN"), err)
			} else {
				bundle.Judge = &jr
				fmt.Println(styleCard.Render(fmt.Sprintf("%s  Judge score: %s\n%s",
					stylePass.Render("JUDGED"),
					styleTitle.Render(fmt.Sprintf("%.1f / 100", jr.Overall)),
					styleMuted.Render(jr.Summary))))
			}
		case "submit":
			if err := client.ValidatePublishable(bundle); err != nil {
				fmt.Printf("%s  Cannot submit %s: %v\n", styleFail.Render("SKIP"), runLabel(bundle.Meta), err)
				continue
			}
			fmt.Printf("▶ Uploading %s to %s…\n", runLabel(bundle.Meta), cfg.CloudURL)
			subRes, subErr := client.Submit(cfg.CloudURL, cfg.CloudToken, bundle)
			if subErr != nil {
				fmt.Printf("%s  Submit failed (%s): %v\n", styleFail.Render("FAIL"), runLabel(bundle.Meta), subErr)
			} else {
				bundle.Meta.SubmittedURL = subRes.URL
				_ = store.SaveMeta(bundle.Dir, bundle.Meta)
				fmt.Println(styleCard.Render(fmt.Sprintf("%s  Submitted to cloud\n%s",
					stylePass.Render("LIVE"),
					styleAccent.Render(subRes.URL))))
			}
		case "done":
			return nil
		}
	}
}

// finishEval reports whether the automatic evaluation was interrupted, then releases its signal
// context. The interruption is read before cancel runs: cancel itself cancels evalCtx, so checking
// afterwards would treat every completed evaluation as a Ctrl+C.
func finishEval(evalCtx context.Context, cancel context.CancelFunc) error {
	err := evalCtx.Err()
	cancel()
	return err
}

// wizardJudgeDefaults is what the wizard's judge model prompt shows for a chosen harness.
type wizardJudgeDefaults struct {
	placeholder string // shown in the empty model input
	effort      string // effort passed to the judge
	description string // help line under the model input
}

// wizardJudgeDefaultsFor returns the model prompt defaults for judge harness jh. The default judge
// harness shows and uses the default judge model and effort; any other harness keeps its own.
func wizardJudgeDefaultsFor(jh string) wizardJudgeDefaults {
	if jh == judge.DefaultJudgeHarness {
		return wizardJudgeDefaults{
			placeholder: judge.DefaultJudgeModel,
			effort:      judge.DefaultJudgeEffort,
			description: fmt.Sprintf("Leave blank for %s (effort %s)", judge.DefaultJudgeModel, judge.DefaultJudgeEffort),
		}
	}
	return wizardJudgeDefaults{
		placeholder: "default",
		description: "Leave blank for harness default",
	}
}

func renderEvalCard(meta runstore.RunMeta, ev runstore.EvalReport) {
	badge := styleFail.Render("FAIL")
	if ev.Passed {
		badge = stylePass.Render("PASS")
	}
	lines := []string{
		fmt.Sprintf("%s  %s  %s", badge, styleTitle.Render(meta.ID), styleMuted.Render(fmt.Sprintf("(%.1fs · %d files · %d LOC)", meta.WallSeconds, meta.FilesChanged, meta.SourceLOC))),
	}
	if ev.ZeroAssetOK != nil {
		lines = append(lines, fmt.Sprintf("  Gate  Zero-Asset=%s · Rail=%s · Det=%s · Parity=%s · CF=%s",
			fmtBoolPtr(ev.ZeroAssetOK), fmtBoolPtr(ev.RailOK), fmtBoolPtr(ev.DeterminismOK), fmtBoolPtr(ev.ParityOK), fmtBoolPtr(ev.CounterfactualOK)))
	} else {
		lines = append(lines, fmt.Sprintf("  Build %d · Tests %d pass/%d fail · HTTP %d · Non-blank %.1f%% · Console err %d",
			ev.BuildExit, ev.TestsPassed, ev.TestsFailed, ev.HTTPStatus, ev.NonBlankRatio*100, len(ev.ConsoleErrors)))
	}
	if ev.AvgFPS > 0 {
		rt := "Offline"
		if ev.Realtime != nil && *ev.Realtime {
			rt = "Real-Time ✓"
		}
		lines = append(lines, fmt.Sprintf("  Perf  %s  (p95 %.1f ms/frame · %s)", styleAccent.Render(fmt.Sprintf("%.1f FPS", ev.AvgFPS)), ev.P95FrameMs, rt))
	}
	if ev.VideoFile != "" {
		lines = append(lines, fmt.Sprintf("  Video %s (%d segments)", styleTitle.Render(ev.VideoFile), len(ev.SegmentVideos)))
	}
	if ev.FailureReason != "" {
		lines = append(lines, styleMuted.Render("  Reason: "+ev.FailureReason))
	}
	fmt.Println(styleCard.Render(strings.Join(lines, "\n")))
}

func pickJudgeHarnessInteractive(ctx context.Context) (string, error) {
	detected := harness.Detect()
	var opts []huh.Option[string]
	var selected string
	for _, h := range detected {
		if h.Installed {
			meta := h.Path
			if h.Version != "" {
				meta = h.Version
			}
			if h.ID == judge.DefaultJudgeHarness {
				// The default judge harness is listed first and pre-selected when installed.
				opt := huh.NewOption(fmt.Sprintf("%-10s  %s", h.ID, styleMuted.Render(meta+" (default)")), h.ID)
				opts = append([]huh.Option[string]{opt}, opts...)
				selected = h.ID
				continue
			}
			if selected == "" {
				selected = h.ID
			}
			opts = append(opts, huh.NewOption(fmt.Sprintf("%-10s  %s", h.ID, styleMuted.Render(meta)), h.ID))
		}
	}
	if len(opts) == 0 {
		return "", fmt.Errorf("no agent harness found on PATH for judge; pass --cmd")
	}
	if err := runForm(ctx, huh.NewGroup(
		huh.NewSelect[string]().
			Title("Choose judge agent harness").
			Options(opts...).
			Value(&selected),
	)); err != nil {
		return "", err
	}
	return selected, nil
}
