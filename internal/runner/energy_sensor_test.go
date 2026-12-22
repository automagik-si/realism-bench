package runner

import (
	"bytes"
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

// fakeSensorHost is a machine with the given cards that answers to loopback and one LAN address.
func fakeSensorHost(gpus ...nvidiaGPU) sensorHost {
	return sensorHost{
		nvidiaGPUs: func() []nvidiaGPU { return gpus },
		ownsHost:   func(h string) bool { return h == "127.0.0.1" || h == "localhost" || h == "192.168.1.10" },
	}
}

func clearEnergyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"REALISM_BENCH_POWER_CMD", "REALISM_BENCH_METRICS_URL", "REALISM_BENCH_VLLM_METRICS",
		"LMARK_VLLM_METRICS", "REALISM_VLLM_METRICS", "ALEX_BASE_URL",
	} {
		t.Setenv(k, "")
	}
}

func TestSelectEnergySensor(t *testing.T) {
	const (
		loopback = "http://127.0.0.1:8000/v1" // also what an SSH tunnel looks like
		lan      = "http://192.168.1.77:8000/v1"
		ownLAN   = "http://192.168.1.10:8000/v1"
		public   = "https://gpu.example.com/v1"
	)
	card := func(uuid, name string, mib float64) nvidiaGPU {
		return nvidiaGPU{UUID: uuid, Name: name, MemMiB: mib, Watts: 300}
	}
	pro6000 := card("pro", "NVIDIA RTX PRO 6000 Blackwell Workstation Edition", 97887)
	maxq := card("maxq", "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition", 97887)
	rtx5090 := card("5090", "NVIDIA GeForce RTX 5090", 32607)
	rtx5090b := card("5090b", "NVIDIA GeForce RTX 5090", 32607)
	ti8 := card("ti8", "NVIDIA GeForce RTX 4060 Ti", 8188)
	ti16 := card("ti16", "NVIDIA GeForce RTX 4060 Ti", 16380)
	a100 := card("a100", "NVIDIA A100-SXM4-80GB", 81920)
	eccA6000 := card("a6000", "NVIDIA RTX A6000", 46068)
	noPower := nvidiaGPU{UUID: "silent", Name: "NVIDIA GeForce RTX 5090", MemMiB: 32607}
	noMemory := nvidiaGPU{UUID: "nomem", Name: "NVIDIA GeForce RTX 5090", Watts: 300}
	const (
		missing = "this machine has 0 of the 1"
		vague   = "does not state a card model and one memory size"
	)

	cases := []struct {
		name     string
		hardware string
		endpoint string
		gpus     []nvidiaGPU
		want     []string // metered cards; none means unmeasured
		wantWhy  string
	}{
		// The published fault: a remote card behind a tunnel, metered on the client.
		{name: "tunnel to a remote GPU, client has no NVIDIA card", hardware: "1× NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, wantWhy: missing},
		{name: "tunnel to a remote GPU, client has another NVIDIA card", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, gpus: []nvidiaGPU{rtx5090}, wantWhy: missing},
		{name: "unnamed hardware on loopback", endpoint: loopback, gpus: []nvidiaGPU{rtx5090}, wantWhy: "nothing names the hardware"},
		{name: "unnamed hardware and unknown endpoint", gpus: []nvidiaGPU{rtx5090}, wantWhy: "nothing names the hardware"},

		{name: "matching local GPU", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, gpus: []nvidiaGPU{pro6000}, want: []string{"pro"}},
		{name: "other card not metered", hardware: "RTX 5090 32GB", endpoint: loopback, gpus: []nvidiaGPU{ti8, rtx5090}, want: []string{"5090"}},
		{name: "endpoint is this machine's own address", hardware: "RTX5090 32 GB", endpoint: ownLAN, gpus: []nvidiaGPU{rtx5090}, want: []string{"5090"}},
		{name: "matching pair", hardware: "2x NVIDIA GeForce RTX 5090 32GB", gpus: []nvidiaGPU{rtx5090, rtx5090b}, want: []string{"5090", "5090b"}},
		{name: "mixed cards", hardware: "1x RTX 5090 32GB + 1x RTX PRO 6000 Blackwell 96GB", gpus: []nvidiaGPU{rtx5090, pro6000}, want: []string{"5090", "pro"}},
		{name: "80G notation", hardware: "1x A100-SXM4-80G", gpus: []nvidiaGPU{a100}, want: []string{"a100"}},
		{name: "memory less ECC", hardware: "RTX A6000 48GB", gpus: []nvidiaGPU{eccA6000}, want: []string{"a6000"}},

		{name: "same card, endpoint on the LAN", hardware: "RTX 5090 32GB", endpoint: lan, gpus: []nvidiaGPU{rtx5090}, wantWhy: "on another machine"},
		{name: "same card, public endpoint", hardware: "RTX 5090 32GB", endpoint: public, gpus: []nvidiaGPU{rtx5090}, wantWhy: "on another machine"},
		{name: "Max-Q is another card", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", gpus: []nvidiaGPU{maxq}, wantWhy: missing},
		{name: "Ti is another card", hardware: "RTX 4060 8GB", gpus: []nvidiaGPU{ti8}, wantWhy: missing},
		{name: "8GB card for a 16GB name", hardware: "1x NVIDIA GeForce RTX 4060 Ti 16GB", gpus: []nvidiaGPU{ti8}, wantWhy: missing},
		{name: "memory picks the right one of two sizes", hardware: "1x NVIDIA GeForce RTX 4060 Ti 16GB", gpus: []nvidiaGPU{ti8, ti16}, want: []string{"ti16"}},
		{name: "memory size in the sensor name differs", hardware: "1x NVIDIA A100-SXM4-40GB", gpus: []nvidiaGPU{a100}, wantWhy: missing},
		{name: "name without memory", hardware: "RTX 4060 Ti", gpus: []nvidiaGPU{ti8}, wantWhy: vague},
		{name: "name without model", hardware: "NVIDIA 32GB", gpus: []nvidiaGPU{rtx5090}, wantWhy: vague},
		{name: "card without a memory reading", hardware: "RTX 5090 32GB", gpus: []nvidiaGPU{noMemory}, wantWhy: missing},
		{name: "card without a power reading", hardware: "RTX 5090 32GB", gpus: []nvidiaGPU{noPower}, wantWhy: "reports no power"},

		{name: "more local cards than named", hardware: "1x RTX 5090 32GB", gpus: []nvidiaGPU{rtx5090, rtx5090b}, wantWhy: "has 2 of the 1"},
		{name: "fewer local cards than named", hardware: "2x RTX 5090 32GB", gpus: []nvidiaGPU{rtx5090}, wantWhy: "has 1 of the 2"},
		{name: "only part of a mixed rig is here", hardware: "1x RTX 5090 32GB + 1x RTX PRO 6000 Blackwell 96GB", gpus: []nvidiaGPU{rtx5090}, wantWhy: missing},
		{name: "one card cannot be two items", hardware: "1x RTX 5090 32GB + 1x NVIDIA RTX 5090 32GB", gpus: []nvidiaGPU{rtx5090}, wantWhy: "count twice"},
		{name: "one card cannot be two sizes", hardware: "1x RTX 4060 Ti 8GB + 1x RTX 4060 Ti 16GB", gpus: []nvidiaGPU{ti8}, wantWhy: missing},
		{name: "card without a UUID", hardware: "RTX 5090 32GB", gpus: []nvidiaGPU{card("", "NVIDIA GeForce RTX 5090", 32607)}, wantWhy: "count twice"},

		// Only NVIDIA cards are read automatically, so no CPU or integrated GPU name is accepted.
		{name: "CPU family", hardware: "Intel Core i9", wantWhy: vague},
		{name: "APU family", hardware: "AMD Ryzen AI 9", wantWhy: vague},
		{name: "vendor and number", hardware: "AMD 470", wantWhy: vague},
		{name: "exact CPU", hardware: "Intel Core i9-13900K", wantWhy: vague},
		{name: "integrated GPU", hardware: "AMD Radeon 890M", wantWhy: vague},
		{name: "APU with a plus sign is one item", hardware: "AMD Ryzen AI Max+ 395 128GB", gpus: []nvidiaGPU{rtx5090}, wantWhy: `0 of the 1 "AMD Ryzen AI Max+ 395 128GB"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			t.Setenv("ALEX_BASE_URL", tc.endpoint)
			// --local is a statement about the route, never about whose sensors to read.
			got, why := selectEnergySensor(TelemetryOpts{Harness: "alex", IsLocalOverride: true, HardwareGPUs: tc.hardware}, fakeSensorHost(tc.gpus...))
			if (why == "") != (len(tc.want) > 0) || !strings.Contains(why, tc.wantWhy) {
				t.Fatalf("cards %v, refusal %q; want cards %v, refusal %q", got, why, tc.want, tc.wantWhy)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("metered cards = %v, want %v", got, tc.want)
			}
			for _, id := range tc.want {
				if !got[id] {
					t.Fatalf("metered cards = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestEndpointIsElsewhereReadsEachRoute(t *testing.T) {
	owns := func(h string) bool { return h == "127.0.0.1" }
	const remote = "http://192.168.1.77:8000/v1"
	for _, tc := range []struct {
		name string
		opts TelemetryOpts
		env  map[string]string
		want bool
	}{
		{name: "nothing configured", opts: TelemetryOpts{Harness: "alex"}},
		{name: "metrics URL on another machine", opts: TelemetryOpts{Harness: "custom", VLLMMetricsURL: "http://192.168.1.77:8000/metrics"}, want: true},
		{name: "loopback metrics URL does not hide a remote base URL", opts: TelemetryOpts{Harness: "alex", VLLMMetricsURL: "http://127.0.0.1:8000/metrics"}, env: map[string]string{"ALEX_BASE_URL": remote}, want: true},
		{name: "claude", opts: TelemetryOpts{Harness: "claude"}, env: map[string]string{"ANTHROPIC_BASE_URL": remote}, want: true},
		{name: "unresolved variable", opts: TelemetryOpts{Harness: "alex"}, env: map[string]string{"ALEX_BASE_URL": "http://${RIG_HOST}:8000/v1"}, want: true},
		{name: "URL without a scheme", opts: TelemetryOpts{Harness: "alex"}, env: map[string]string{"ALEX_BASE_URL": "rig:8000/v1"}, want: true},
		{name: "blank URL is not a URL", opts: TelemetryOpts{Harness: "alex"}, env: map[string]string{"ALEX_BASE_URL": "  "}},
		{name: "codex", opts: TelemetryOpts{Harness: "codex"}, env: map[string]string{"OPENAI_BASE_URL": remote}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := endpointIsElsewhere(tc.opts, owns); got != tc.want {
				t.Fatalf("endpointIsElsewhere = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEndpointIsElsewhereOmp(t *testing.T) {
	const (
		local = "http://127.0.0.1:8000/v1"
		rig   = "http://192.168.1.77:8000/v1"
	)
	file := func(first, firstURL, second, secondURL string) string {
		return "# two providers\nproviders:\n" +
			"  " + first + ": # note\n    baseUrl: " + firstURL + " # note\n    models:\n      - id: small\n" +
			"  \"" + second + "\":\n    models:\n      - id: big\n        name: Big\n    baseUrl: \"" + secondURL + "\"\n"
	}
	localFirst := file("local", local, "rig", rig)
	rigFirst := file("rig", rig, "local", local)
	for _, tc := range []struct {
		name, profile, model, models string
		want                         bool
	}{
		{name: "selected provider is remote, listed second", profile: "mixed", model: "rig/big", models: localFirst, want: true},
		{name: "selected provider is local, listed second", profile: "mixed", model: "local/small", models: rigFirst},
		{name: "model without a provider may be either", profile: "mixed", model: "small", models: localFirst, want: true},
		{name: "vendor prefix is not a provider", profile: "mixed", model: "Qwen/big", models: localFirst, want: true},
		{name: "default model may be either", profile: "mixed", model: "default", models: localFirst, want: true},
		{name: "all providers local", profile: "mixed", model: "small", models: file("a", local, "b", local)},
		{name: "default file, remote", model: "rig/big", models: localFirst, want: true},
		{name: "default file, local", model: "local/small", models: localFirst},
		{name: "no file", model: "local/small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tc.models != "" {
				dir := filepath.Join(home, ".omp", "agent")
				if tc.profile != "" {
					dir = filepath.Join(home, ".omp", "profiles", tc.profile, "agent")
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "models.yml"), []byte(tc.models), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			opts := TelemetryOpts{Harness: "omp", Profile: tc.profile, Model: tc.model}
			if got := endpointIsElsewhere(opts, fakeSensorHost().ownsHost); got != tc.want {
				t.Fatalf("endpointIsElsewhere = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEndpointIsElsewhereQwen(t *testing.T) {
	provider := func(url string) string {
		return `{"modelProviders":{"openai":[{"id":"other","baseUrl":"https://gpu.example.com/v1"},{"id":"m1","baseUrl":"` + url + `"}]},"model":{"name":"m1"}}`
	}
	for _, tc := range []struct {
		name, settings, auth string
		want                 bool
	}{
		{name: "loopback", settings: provider("http://127.0.0.1:8000/v1")},
		{name: "LAN", settings: provider("http://192.168.1.77:8000/v1"), want: true},
		{name: "OAuth is a hosted service", settings: provider("http://127.0.0.1:8000/v1"), auth: "qwen-oauth", want: true},
		{name: "no base URL is the hosted default", settings: `{"model":{"name":"m1"}}`, want: true},
		{name: "unreadable settings", settings: `{"modelProviders":`, want: true},
	} {
		for _, snapshot := range []bool{false, true} {
			t.Run(tc.name, func(t *testing.T) {
				clearEnergyEnv(t)
				home, sys := t.TempDir(), t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("QWEN_HOME", home)
				t.Setenv("QWEN_CODE_SYSTEM_SETTINGS_PATH", filepath.Join(sys, "settings.json"))
				t.Setenv("QWEN_CODE_SYSTEM_DEFAULTS_PATH", filepath.Join(sys, "defaults.json"))
				for _, k := range []string{"QWEN_RUNTIME_DIR", "OPENAI_MODEL", "QWEN_MODEL", "OPENAI_BASE_URL"} {
					t.Setenv(k, "")
				}
				t.Setenv("QWEN_AUTH_TYPE", tc.auth)
				if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(tc.settings), 0o644); err != nil {
					t.Fatal(err)
				}
				opts := TelemetryOpts{Harness: "qwen", Model: "m1", WorkDir: t.TempDir()}
				if snapshot { // as the runner passes it: the file is not read again
					loaded, _ := harness.LoadEffectiveQwenSettings(opts.WorkDir)
					opts.QwenSettings = &loaded
					t.Setenv("QWEN_HOME", t.TempDir())
				}
				if got := endpointIsElsewhere(opts, fakeSensorHost().ownsHost); got != tc.want {
					t.Fatalf("endpointIsElsewhere = %v, want %v (snapshot %v)", got, tc.want, snapshot)
				}
			})
		}
	}
}

func TestStartEnergyMonitorOwnership(t *testing.T) {
	remoteGPU := TelemetryOpts{Harness: "alex", HardwareGPUs: "1x NVIDIA RTX PRO 6000 Blackwell 96GB"}
	with := func(o TelemetryOpts, f func(*TelemetryOpts)) TelemetryOpts { f(&o); return o }
	for _, tc := range []struct {
		name       string
		opts       TelemetryOpts
		isLocal    bool
		wantSource string
		wantWatts  float64
		wantWarn   bool
	}{
		{name: "mismatch records nothing", opts: remoteGPU, isLocal: true, wantWarn: true},
		{name: "power-cmd wins over a mismatch", opts: with(remoteGPU, func(o *TelemetryOpts) { o.PowerCmd = "echo 410"; o.ManualWatts = 9 }), isLocal: true, wantSource: "power-cmd", wantWatts: 410},
		{name: "watts wins over a mismatch", opts: with(remoteGPU, func(o *TelemetryOpts) { o.ManualWatts = 350 }), isLocal: true, wantSource: "manual", wantWatts: 350},
		{name: "power-cmd without output is reported", opts: with(remoteGPU, func(o *TelemetryOpts) { o.PowerCmd = "true" }), isLocal: true, wantWarn: true},
		{name: "matching card only", opts: TelemetryOpts{HardwareGPUs: "RTX 5090 32GB"}, isLocal: true, wantSource: "nvidia-smi", wantWatts: 400},
		{name: "cloud run stays silent", opts: TelemetryOpts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			orig := energyHost
			t.Cleanup(func() { energyHost = orig })
			energyHost = fakeSensorHost(
				nvidiaGPU{UUID: "a", Name: "NVIDIA GeForce RTX 5090", MemMiB: 32607, Watts: 400},
				nvidiaGPU{UUID: "b", Name: "NVIDIA GeForce GT 1030", MemMiB: 2048, Watts: 20})

			m := StartEnergyMonitor(tc.opts, tc.isLocal)
			energyHost = fakeSensorHost() // the monitor keeps the host it started with
			e := m.Stop(3600)
			if tc.wantSource == "" {
				if e != nil {
					t.Fatalf("energy = %+v, want none", e)
				}
			} else if e == nil || e.Source != tc.wantSource || math.Abs(e.AvgWatts-tc.wantWatts) > 0.1 {
				t.Fatalf("energy = %+v, want %s at %.0f W", e, tc.wantSource, tc.wantWatts)
			}
			var out bytes.Buffer
			m.WarnIfUnmeasured(&out)
			msg := out.String()
			if (msg != "") != tc.wantWarn {
				t.Fatalf("warning = %q, want one: %v", msg, tc.wantWarn)
			}
			if tc.wantWarn && (!strings.Contains(msg, "energy is unmeasured") || !strings.Contains(msg, "Only NVIDIA cards are read automatically") || !strings.Contains(msg, "--power-cmd") || !strings.Contains(msg, "--watts")) {
				t.Fatalf("warning does not say what to do: %q", msg)
			}
		})
	}
}

func TestParseNvidiaGPUsAndSum(t *testing.T) {
	gpus := parseNvidiaGPUs("GPU-1, NVIDIA GeForce RTX 5090, 32607, 301.50\nGPU-2, NVIDIA T400, 4096, [N/A]\n\n")
	if len(gpus) != 2 || gpus[0] != (nvidiaGPU{"GPU-1", "NVIDIA GeForce RTX 5090", 32607, 301.5}) || gpus[1].Watts != 0 {
		t.Fatalf("gpus = %+v", gpus)
	}
	if w, ok := sumNvidiaWatts(gpus, map[string]bool{"GPU-1": true}); !ok || w != 301.5 {
		t.Fatalf("sum = %v %v, want 301.5", w, ok)
	}
	if w, ok := sumNvidiaWatts(gpus, map[string]bool{"GPU-1": true, "GPU-2": true}); ok {
		t.Fatalf("partial sum %v must not pass as the whole", w)
	}
}

// A run whose recipe names hardware this machine lacks is saved without energy and without a
// cost: neither a zero nor an "electricity" bill.
func TestExecuteUnmeasuredEnergyHasNoCost(t *testing.T) {
	clearEnergyEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ALEX_BASE_URL", "http://127.0.0.1:9/v1")
	origHost, origAgent := energyHost, runAgent
	t.Cleanup(func() { energyHost, runAgent = origHost, origAgent })
	energyHost = fakeSensorHost()
	runAgent = func(context.Context, []string, hud.Options) (hud.Result, error) {
		now := time.Now()
		return hud.Result{StartedAt: now, EndedAt: now, WallS: 3600}, nil
	}
	taskDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(taskDir, "starter"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "starter", "index.html"), []byte("<!doctype html>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := runstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := Execute(context.Background(), st, RunRequest{
		Task:        tasks.Task{ID: "r-rain-window", Dir: taskDir, StarterDir: "starter", Prompt: "build", SuiteVersion: "2.0"},
		User:        "tester",
		Harness:     "custom",
		CustomCmd:   "true",
		Model:       "local/test-weights",
		IsLocal:     true,
		DisableHUD:  true,
		SkipMetrics: true,
		Recipe:      &runstore.RecipeInfo{ID: "r", HardwareGPUs: "1x NVIDIA RTX PRO 6000 Blackwell 96GB"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := bundle.Meta
	if m.Energy != nil {
		t.Fatalf("energy = %+v, want none", m.Energy)
	}
	if !m.IsLocal || m.Usage == nil || m.Usage.CostSource != "" || m.Usage.CostUSD != 0 {
		t.Fatalf("is_local=%v usage=%+v, want a local run with no cost source", m.IsLocal, m.Usage)
	}
}

func TestIsThisMachine(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "box.localhost": true, "127.0.0.1": true, "::1": true, "0.0.0.0": true,
		"192.0.2.1": false, "gpu.example.com": false, "unresolved-rig.local": false,
	} {
		if got := isThisMachine(host); got != want {
			t.Errorf("isThisMachine(%q) = %v, want %v", host, got, want)
		}
	}
}
