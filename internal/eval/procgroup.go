package eval

import (
	"os"
	"os/exec"
	"sync"
)

var watchExit = waitExit // a variable only for the tests

// processGroup is a command with all that it starts, except programs that leave the group on purpose. After
// lead and the start of the command, one goroutine calls awaitExit, and then collect is called.
//
// Without a way to see the exit without collecting the command (see waitExit), nothing may signal the group
// any more: its ID could belong to somebody else. Then only the command itself can be ended, and what it
// leaves behind keeps running.
type processGroup struct {
	cmd *exec.Cmd

	mu     sync.Mutex
	kill   func() error // nil once the process ID may belong to somebody else
	killed bool         // the whole group, not only the command

	collected bool // by awaitExit
	err       error
}

func (g *processGroup) lead(cmd *exec.Cmd) {
	setProcessGroup(cmd)
	g.cmd, g.kill = cmd, func() error { // called with g.mu held
		g.killed = true
		return killProcessGroup(cmd)
	}
}

func (g *processGroup) killGroup() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.kill == nil {
		return os.ErrProcessDone
	}
	return g.kill()
}

// awaitExit returns when the command has exited. What it left behind still runs then.
func (g *processGroup) awaitExit() {
	if watchExit(g.cmd) == nil {
		return
	}
	g.mu.Lock()
	g.kill = g.cmd.Process.Kill // knows by itself when the process is gone
	g.mu.Unlock()
	g.err, g.collected = g.cmd.Wait(), true
}

// collect ends what the command left behind, while its process ID still names the group and no other. Then it
// collects the command and gives its result. If the group was killed, now or before, it also waits until that is gone.
func (g *processGroup) collect() error {
	g.mu.Lock()
	if !g.collected {
		_ = g.kill()
		g.kill = nil
	}
	killed := g.killed
	g.mu.Unlock()
	if !g.collected {
		g.err = g.cmd.Wait()
	}
	if killed {
		waitProcessGroupGone(g.cmd)
	}
	return g.err
}
