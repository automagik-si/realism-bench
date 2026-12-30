package eval

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// installScene installs the packages of a scene. It needs those for development (Vite) and their optional parts,
// whatever the npm settings of this machine leave out. npm reads the name in both spellings.
func installScene(ctx context.Context, workDir, command string) (int, string) {
	const every = "=prod\n\ndev\n\noptional\n\npeer"
	return runShell(ctx, workDir, command, 3*time.Minute, []string{"npm_config_include" + every, "NPM_CONFIG_INCLUDE" + every})
}

var nodeVersion = regexp.MustCompile(`(?m)^v(\d+)\.(\d+)\.\d+`)

// nodeFault tells whether the Node of this machine is missing or too old for every scene. It asks before anything
// of the scene starts, and from the root folder, because some version managers read the folder they are called in.
// So a scene cannot use it to escape a verdict. Whatever else goes wrong later counts as a failure of the scene.
func nodeFault(ctx context.Context) error {
	const needs = "the scenes need Node 20.19, 22.12 or newer"
	code, out := runShell(ctx, "/", "node --version", 30*time.Second, nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("Node does not start on this computer (%s): %s", needs, tailLine(out))
	}
	v := nodeVersion.FindStringSubmatch(out)
	if v == nil {
		return nil
	}
	major, _ := strconv.Atoi(v[1])
	minor, _ := strconv.Atoi(v[2])
	if major > 22 || (major == 22 && minor >= 12) || (major == 20 && minor >= 19) {
		return nil
	}
	return fmt.Errorf("this computer has Node %s, but %s", v[0], needs)
}
