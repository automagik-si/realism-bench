// Package judge evaluates a completed run by launching another agent harness as the judge
// (zero direct LLM SDK or API key plumbing) and validates judge.json against a JSON Schema.
package judge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Default judge preset: Gemini 4 Neon Medium through the Antigravity CLI (agy).
const (
	DefaultJudgeHarness = "agy"
	DefaultJudgeModel   = "gemini-4-neon-medium"
	DefaultJudgeEffort  = "medium"
)

type Request struct {
	RunID        string
	JudgeHarness string
	JudgeModel   string
	Effort       string
	Yolo         bool
	CustomCmd    string
	DisableHUD   bool
	Headless     bool // run the judge non-interactively (print/exec mode) and exit when done
}

// ApplyDefaults trims the request's harness, model, effort and custom command and fills the
// default judge preset. A custom command only gets the "custom" harness name. Otherwise an empty
// harness becomes DefaultJudgeHarness, and only for that harness are an empty model and effort
// filled with DefaultJudgeModel and DefaultJudgeEffort; explicit values are never replaced, and
// other harnesses keep their own defaults. The harness is stored lowercase, the name
// harness.BuildCommand launches, so the recorded judge_harness matches the launched binary.
func ApplyDefaults(req Request) Request {
	req.JudgeHarness = strings.ToLower(strings.TrimSpace(req.JudgeHarness))
	req.JudgeModel = strings.TrimSpace(req.JudgeModel)
	req.Effort = strings.TrimSpace(req.Effort)
	req.CustomCmd = strings.TrimSpace(req.CustomCmd)
	if req.CustomCmd != "" {
		if req.JudgeHarness == "" {
			req.JudgeHarness = "custom"
		}
		return req
	}
	if req.JudgeHarness == "" {
		req.JudgeHarness = DefaultJudgeHarness
	}
	if req.JudgeHarness == DefaultJudgeHarness {
		if req.JudgeModel == "" {
			req.JudgeModel = DefaultJudgeModel
		}
		if req.Effort == "" {
			req.Effort = DefaultJudgeEffort
		}
	}
	return req
}

// dshHeadlessProfile is the profile dsh always launches in headless mode.
const dshHeadlessProfile = "headless"

// ValidateRequest applies ApplyDefaults and refuses a request whose launch would not match its
// recorded identity. It needs no run store, so callers can reject a bad request before touching
// one. Headless dsh always runs the "headless" profile, so another --model is rejected before launch
// and an empty one becomes "headless", keeping the launched profile and judge_model in step.
// The match is case-sensitive, like dsh profile discovery, so "HEADLESS" is rejected too.
func ValidateRequest(req Request) (Request, error) {
	req = ApplyDefaults(req)
	if req.JudgeHarness == "dsh" && req.Headless && req.CustomCmd == "" {
		if req.JudgeModel != "" && req.JudgeModel != dshHeadlessProfile {
			return req, fmt.Errorf("dsh headless judge uses the %q profile; omit --model or pass --model %s", dshHeadlessProfile, dshHeadlessProfile)
		}
		req.JudgeModel = dshHeadlessProfile
	}
	return req, nil
}

// launchOpts maps a resolved judge request onto the harness launch options.
func launchOpts(req Request, prompt, promptFile string) harness.LaunchOpts {
	return harness.LaunchOpts{
		Harness:    req.JudgeHarness,
		Model:      req.JudgeModel,
		Effort:     req.Effort,
		Yolo:       req.Yolo,
		Headless:   req.Headless,
		Prompt:     prompt,
		PromptFile: promptFile,
		CustomCmd:  req.CustomCmd,
	}
}

const judgeSchemaJSON = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["overall", "summary", "criteria"],
  "properties": {
    "overall": { "type": "number", "minimum": 0, "maximum": 100 },
    "summary": { "type": "string", "minLength": 1 },
    "strengths": { "type": "array", "items": { "type": "string" } },
    "issues": { "type": "array", "items": { "type": "string" } },
    "criteria": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "required": ["id", "score", "notes"],
        "properties": {
          "id": { "type": "string", "minLength": 1 },
          "score": { "type": "number", "minimum": 0, "maximum": 10 },
          "weight": { "type": "number", "minimum": 0 },
          "notes": { "type": "string", "minLength": 1 },
          "evidence": { "type": "array", "items": { "type": "string" } }
        }
      }
    }
  }
}`

// Run writes JUDGE_PROMPT.md, launches the chosen judge agent harness attached to the user's
// terminal, and validates the resulting judge.json.
//
// A launched judge reads its prompt from, and writes its verdict into, a fresh per-invocation
// staging directory inside the run directory (the judge's working directory, so
// workspace-sandboxed harnesses can reach it). Only a verdict this invocation wrote, from a judge
// that exited with status 0, and that passes validation replaces the run's judge.json; a judge
// that writes nothing, writes invalid JSON or fails leaves an earlier judge.json as it was. The
// manual judge keeps JUDGE_PROMPT.md and judge.json at the run directory root.
func Run(ctx context.Context, store *runstore.Store, req Request) (runstore.JudgeReport, error) {
	req, err := ValidateRequest(req)
	if err != nil {
		return runstore.JudgeReport{}, err
	}
	bundle, err := store.Load(req.RunID)
	if err != nil {
		return runstore.JudgeReport{}, err
	}
	rubric := loadTask(bundle.Meta).Rubric
	if strings.TrimSpace(rubric) == "" {
		rubric = "Score correctness, architecture, UX/visuals, and tests from 0 to 10 with file:line evidence."
	}

	// The manual judge works on the run directory itself. Every launched judge gets its own
	// staging directory holding both its prompt and its output, so judges overlapping on one run
	// never read each other's prompt or follow each other's output path.
	outPath := filepath.Join(bundle.Dir, "judge.json")
	promptFile := filepath.Join(bundle.Dir, "JUDGE_PROMPT.md")
	if req.JudgeHarness != "manual" {
		tmpDir, err := os.MkdirTemp(bundle.Dir, ".judge-run-")
		if err != nil {
			return runstore.JudgeReport{}, fmt.Errorf("create judge staging dir: %w", err)
		}
		defer os.RemoveAll(tmpDir)
		absTmp, err := filepath.Abs(tmpDir)
		if err != nil {
			return runstore.JudgeReport{}, err
		}
		outPath = filepath.Join(absTmp, "judge.json")
		promptFile = filepath.Join(absTmp, "JUDGE_PROMPT.md")
	}
	prompt := buildJudgePrompt(bundle, rubric, outPath)
	if err := os.WriteFile(promptFile, []byte(prompt), 0o644); err != nil {
		return runstore.JudgeReport{}, err
	}

	argv, err := harness.BuildCommand(launchOpts(req, prompt, promptFile))
	if err != nil {
		return runstore.JudgeReport{}, err
	}

	if req.JudgeHarness == "manual" {
		fmt.Printf("\nJudge prompt ready: %s\n", promptFile)
		fmt.Printf("Write validated JSON to: %s\n", outPath)
		return runstore.JudgeReport{}, fmt.Errorf("manual judge: write %s and re-run validation", outPath)
	}

	res, err := hud.Run(ctx, argv, hud.Options{
		WorkDir:    bundle.Dir,
		Task:       "judge:" + bundle.Meta.Task,
		User:       bundle.Meta.User,
		Harness:    req.JudgeHarness,
		Model:      req.JudgeModel,
		Effort:     req.Effort,
		RunID:      bundle.Meta.ID,
		DisableHUD: req.DisableHUD || req.Headless,
		Env: []string{
			"LMARK_JUDGE_OUTPUT=" + outPath,
			"LMARK_PROMPT_FILE=" + promptFile,
			"LMARK_PROMPT=" + prompt,
		},
	})
	if err != nil {
		return runstore.JudgeReport{}, err
	}
	// hud.Run reports a normal non-zero exit in res.ExitCode, not err. A judge that failed is
	// not trusted, even if it wrote a valid verdict first.
	if res.ExitCode != 0 {
		return runstore.JudgeReport{}, fmt.Errorf("judge harness %q exited with status %d", req.JudgeHarness, res.ExitCode)
	}

	return LoadAndValidate(bundle, outPath, req.JudgeHarness, req.JudgeModel, store)
}

// loadTask loads the run's task for the suite it was run under, falling back to the default suite.
func loadTask(meta runstore.RunMeta) tasks.Task {
	if meta.SuiteVersion != "" {
		if t, err := tasks.LoadForSuite(meta.Task, meta.SuiteVersion); err == nil {
			return t
		}
	}
	t, _ := tasks.Load(meta.Task)
	return t
}

// LoadAndValidate validates judge.json against the JSON Schema and stamps judge metadata.
// The launch identity fixed by the caller is authoritative: a non-empty judgeHarness or
// judgeModel always replaces what the judge wrote. Only when no model was fixed may the judge
// report the model it observed; a report without one is stamped "default".
func LoadAndValidate(bundle runstore.RunBundle, path, judgeHarness, judgeModel string, store *runstore.Store) (runstore.JudgeReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return runstore.JudgeReport{}, fmt.Errorf("judge did not produce %s: %w", path, err)
	}
	if err := ValidateBytes(raw); err != nil {
		return runstore.JudgeReport{}, fmt.Errorf("invalid judge.json: %w", err)
	}
	var rep runstore.JudgeReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return runstore.JudgeReport{}, err
	}
	rep.RunID = bundle.Meta.ID
	judgeHarness = strings.TrimSpace(judgeHarness)
	judgeModel = strings.TrimSpace(judgeModel)
	rep.JudgeHarness = strings.TrimSpace(rep.JudgeHarness)
	rep.JudgeModel = strings.TrimSpace(rep.JudgeModel)
	if judgeHarness != "" {
		rep.JudgeHarness = judgeHarness
	}
	if judgeModel != "" {
		rep.JudgeModel = judgeModel
	} else if rep.JudgeModel == "" {
		rep.JudgeModel = "default"
	}
	rep.JudgedAt = time.Now().UTC()
	if store != nil {
		if err := store.SaveJudge(bundle.Dir, rep); err != nil {
			return runstore.JudgeReport{}, fmt.Errorf("save judge.json: %w", err)
		}
	}
	return rep, nil
}

func ValidateBytes(raw []byte) error {
	c := jsonschema.NewCompiler()
	schemaDoc, err := jsonschema.UnmarshalJSON(strings.NewReader(judgeSchemaJSON))
	if err != nil {
		return err
	}
	if err := c.AddResource("judge.schema.json", schemaDoc); err != nil {
		return err
	}
	sch, err := c.Compile("judge.schema.json")
	if err != nil {
		return err
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return sch.Validate(inst)
}

func buildJudgePrompt(b runstore.RunBundle, rubric, outPath string) string {
	var sb strings.Builder
	sb.WriteString("# lmark Independent Code & Output Judge\n\n")
	sb.WriteString("You are acting as an **independent, strict evaluator** for an `lmark` benchmark submission.\n")
	sb.WriteString("Do NOT modify any code inside `workspace/`. Inspect the workspace, automated evaluation report, and screenshots/video, then write your verdict as valid JSON to `")
	sb.WriteString(outPath)
	sb.WriteString("`.\n\n")
	sb.WriteString("## Files to Inspect\n")
	sb.WriteString("- Workspace source code: `./workspace/`\n")
	sb.WriteString("- Task prompt: `./workspace/PROMPT.md`\n")
	sb.WriteString("- Objective eval report: `./eval.json`\n")
	sb.WriteString("- Screenshots: `./screenshots/`\n")
	if b.Eval != nil && len(b.Eval.OffRailShots) > 0 {
		sb.WriteString("- Off-rail 4-angle shots: `./offrail/`\n")
	}
	if b.Eval != nil && b.Eval.VideoFile != "" {
		sb.WriteString("- Showcase video: `./" + b.Eval.VideoFile + "`\n")
	}
	sb.WriteString("\n## Rubric\n\n")
	sb.WriteString(rubric)
	sb.WriteString("\n\n## Required Output (`" + outPath + "`)\n")
	sb.WriteString("Write ONLY valid JSON matching this structure:\n```json\n")
	sb.WriteString(`{
  "overall": 82.5,
  "summary": "Concise overall assessment grounded in observed code and output.",
  "strengths": ["Concrete strength with file:line"],
  "issues": ["Concrete gap or bug with file:line"],
  "criteria": [
    {
      "id": "visual_fidelity",
      "score": 8.5,
      "weight": 3,
      "notes": "Evidence-backed justification.",
      "evidence": ["src/renderer.ts:42"]
    }
  ]
}
`)
	sb.WriteString("```\n")
	return sb.String()
}
