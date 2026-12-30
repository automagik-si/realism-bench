package eval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// installScene installs the packages of a scene. It needs those for development (Vite) and their optional parts,
// whatever the npm settings of this machine leave out. npm reads the name in both spellings.
func installScene(ctx context.Context, workDir, command string) (int, string) {
	const every = "=prod\n\ndev\n\noptional\n\npeer"
	return runShell(ctx, workDir, command, 3*time.Minute, []string{"npm_config_include" + every, "NPM_CONFIG_INCLUDE" + every})
}

// toolsFault tells whether a scene that did not install or build is no fault of the scene: then the untouched
// starter scene does not build here either. It gets new packages if the scene got some (fresh), and else those
// that the scene had. A scene with an install command of its own cannot be compared.
func toolsFault(ctx context.Context, task tasks.Task, cfg app.Config, pol Policy, workDir string, fresh bool) error {
	raw, err := task.ReadStarterFile("realism.json")
	if err != nil {
		return nil
	}
	starter, err := parseLenientConfig(raw)
	if err != nil || cfg.Install != starter.Install || !strings.HasPrefix(cfg.Install, "npm ") {
		return nil
	}
	dir, err := os.MkdirTemp("", "rb-starter-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	scene := filepath.Join(dir, "scene")
	if err := task.CopyStarter(scene); err != nil {
		return err
	}
	const needs = "the scenes need npm, its registry and Node 20.19, 22.12 or newer"
	if fresh {
		if code, out := installScene(ctx, scene, starter.Install); code != 0 {
			return fmt.Errorf("the untouched starter scene does not install on this computer either (%s): %s", needs, tailLine(out))
		}
	} else {
		packages, err := filepath.Abs(filepath.Join(workDir, "node_modules"))
		if err != nil {
			return err
		}
		if err := os.Symlink(packages, filepath.Join(scene, "node_modules")); err != nil {
			return err
		}
	}
	built, err := buildScene(ctx, scene, starter, pol)
	if err != nil {
		return err
	}
	if built.code != 0 {
		if fresh {
			return fmt.Errorf("the untouched starter scene does not build on this computer either (%s): %s", needs, tailLine(built.out))
		}
		return fmt.Errorf("the untouched starter scene does not build with the packages of this run either (%s). If they are incomplete, remove %s first: %s",
			needs, filepath.Join(workDir, "node_modules"), tailLine(built.out))
	}
	return nil
}
