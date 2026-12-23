// Package preview launches and manages live local previews of evaluated workspaces.
package preview

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/app"
	"github.com/automagik-si/realism-bench/v2/internal/scenefile"
)

type Instance struct {
	RunID string
	Port  int
	URL   string
	cmd   *exec.Cmd
}

type Manager struct {
	mu      sync.Mutex
	running map[string]*Instance
}

func NewManager() *Manager {
	return &Manager{running: make(map[string]*Instance)}
}

func (m *Manager) Start(runID, workDir string) (*Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if inst, ok := m.running[runID]; ok {
		return inst, nil
	}
	cfg, _, err := app.ReadConfig(workDir)
	if err != nil {
		// Lenient fallback if install is empty
		raw, rerr := scenefile.Read(filepath.Join(workDir, "lmark.json"), 1<<20)
		if rerr != nil {
			return nil, err
		}
		var tmp struct {
			Serve string `json:"serve"`
			Port  int    `json:"port"`
			Entry string `json:"entry"`
		}
		if perr := parseSimple(raw, &tmp); perr != nil || strings.TrimSpace(tmp.Serve) == "" {
			return nil, err
		}
		cfg = app.Config{Serve: tmp.Serve, Port: tmp.Port, Entry: tmp.Entry}
	}
	port := cfg.Port
	if port == 0 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		port = ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
	}
	cmd := exec.Command("sh", "-c", cfg.Serve)
	cmd.Dir = workDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	entry := cfg.Entry
	if entry == "" {
		entry = "/"
	}
	inst := &Instance{
		RunID: runID,
		Port:  port,
		URL:   fmt.Sprintf("http://127.0.0.1:%d%s", port, entry),
		cmd:   cmd,
	}
	m.running[runID] = inst
	time.Sleep(400 * time.Millisecond)
	return inst, nil
}

func (m *Manager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, inst := range m.running {
		if inst.cmd != nil && inst.cmd.Process != nil {
			_ = syscall.Kill(-inst.cmd.Process.Pid, syscall.SIGTERM)
		}
		delete(m.running, id)
	}
}
