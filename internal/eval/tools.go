package eval

import (
	"context"
	"time"
)

// installScene installs the packages of a scene. It needs those for development (Vite) and their optional parts,
// whatever the npm settings of this machine leave out. npm reads the name in both spellings.
func installScene(ctx context.Context, workDir, command string) (int, string) {
	const every = "=prod\n\ndev\n\noptional\n\npeer"
	return runShell(ctx, workDir, command, 3*time.Minute, []string{"npm_config_include" + every, "NPM_CONFIG_INCLUDE" + every})
}
