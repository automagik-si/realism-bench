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

	"github.com/automagik-si/realism-bench/v2/internal/hud"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const (
	apuCPU     = "AMD Ryzen AI 9 HX 370 w/ Radeon 890M"
	desktopCPU = "13th Gen Intel(R) Core(TM) i9-13900K"
)

// fakeSensorHost is a machine with the given CPU and cards. A readable RAPL counter and an amdgpu
// sensor are always present, so a refusal is a decision and never a missing file.
func fakeSensorHost(t *testing.T, cpu string, gpus ...nvidiaGPU) sensorHost {
	t.Helper()
	hwmon := filepath.Join(t.TempDir(), "power1_average")
	if err := os.WriteFile(hwmon, []byte("11000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sensorHost{
		nvidiaGPUs:      func() []nvidiaGPU { return gpus },
		cpuModel:        func() string { return cpu },
		rapl:            func() (raplDomain, bool) { return raplDomain{path: "rapl"}, true },
		amdgpuPowerFile: func() (string, bool) { return hwmon, true },
		ownsHost:        func(h string) bool { return h == "127.0.0.1" || h == "localhost" || h == "192.168.1.10" },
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
	card := func(uuid, name string) nvidiaGPU { return nvidiaGPU{UUID: uuid, Name: name, Watts: 300} }
	pro6000 := card("pro", "NVIDIA RTX PRO 6000 Blackwell Workstation Edition")
	maxq := card("maxq", "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition")
	rtx5090 := card("5090", "NVIDIA GeForce RTX 5090")
	rtx5090b := card("5090b", "NVIDIA GeForce RTX 5090")
	rtx4070ti := card("4070ti", "NVIDIA GeForce RTX 4070 Ti")
	a100 := card("a100", "NVIDIA A100-SXM4-80GB")
	silent := nvidiaGPU{UUID: "silent", Name: "NVIDIA GeForce RTX 5090"}

	cases := []struct {
		name     string
		hardware string
		endpoint string
		cpu      string
		gpus     []nvidiaGPU
		noRAPL   bool
		want     string // sensor source; "" means unmeasured
		wantGPUs []string
		wantWhy  string
	}{
		// The published fault: a remote card behind a tunnel, metered on the client's APU.
		{name: "tunnel to a discrete GPU from an APU client", hardware: "1× NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, cpu: apuCPU, wantWhy: "no power sensor on this machine belongs to"},
		{name: "same without RAPL access", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, cpu: apuCPU, noRAPL: true, wantWhy: "no power sensor on this machine belongs to"},
		{name: "tunnel, client has another NVIDIA card", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "no power sensor on this machine belongs to"},

		{name: "unnamed hardware on loopback", endpoint: loopback, cpu: apuCPU, wantWhy: "nothing names the hardware"},
		{name: "unnamed hardware with a local NVIDIA card", endpoint: loopback, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "nothing names the hardware"},
		{name: "unnamed hardware and unknown endpoint", cpu: apuCPU, wantWhy: "nothing names the hardware"},
		{name: "name without a model number", hardware: "NVIDIA GPU", endpoint: loopback, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "does not identify a device model"},

		{name: "matching local GPU", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", endpoint: loopback, cpu: apuCPU, gpus: []nvidiaGPU{pro6000}, want: "nvidia-smi", wantGPUs: []string{"pro"}},
		{name: "matching GPU, other card not metered", hardware: "RTX 5090", endpoint: loopback, cpu: desktopCPU, gpus: []nvidiaGPU{rtx4070ti, rtx5090}, want: "nvidia-smi", wantGPUs: []string{"5090"}},
		{name: "matching GPU, endpoint unknown", hardware: "RTX5090 32 GB", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, want: "nvidia-smi", wantGPUs: []string{"5090"}},
		{name: "matching GPU, endpoint is this machine's own address", hardware: "RTX 5090", endpoint: ownLAN, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, want: "nvidia-smi", wantGPUs: []string{"5090"}},
		{name: "matching pair", hardware: "2x NVIDIA GeForce RTX 5090 32GB", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090, rtx5090b}, want: "nvidia-smi", wantGPUs: []string{"5090", "5090b"}},
		{name: "mixed cards", hardware: "1x RTX 5090 + 1x RTX 4070 Ti", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090, rtx4070ti}, want: "nvidia-smi", wantGPUs: []string{"4070ti", "5090"}},

		{name: "same card model, endpoint on the LAN", hardware: "RTX 5090", endpoint: lan, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "endpoint is on another machine"},
		{name: "same card model, public endpoint", hardware: "RTX 5090", endpoint: public, cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "endpoint is on another machine"},
		{name: "Max-Q variant is another card", hardware: "1x NVIDIA RTX PRO 6000 Blackwell 96GB", cpu: desktopCPU, gpus: []nvidiaGPU{maxq}, wantWhy: "no power sensor on this machine belongs to"},
		{name: "Ti variant is another card", hardware: "RTX 4070", cpu: desktopCPU, gpus: []nvidiaGPU{rtx4070ti}, wantWhy: "no power sensor on this machine belongs to"},
		{name: "memory size differs", hardware: "1x NVIDIA A100-SXM4-40GB", cpu: desktopCPU, gpus: []nvidiaGPU{a100}, wantWhy: "no power sensor on this machine belongs to"},
		{name: "more local cards than named", hardware: "1x RTX 5090", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090, rtx5090b}, wantWhy: "2 matching cards"},
		{name: "fewer local cards than named", hardware: "2x RTX 5090", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "1 matching cards"},
		{name: "only part of a mixed rig is here", hardware: "1x RTX 5090 + 1x RTX PRO 6000 Blackwell", cpu: desktopCPU, gpus: []nvidiaGPU{rtx5090}, wantWhy: "no power sensor on this machine belongs to"},
		{name: "matching card without a power reading", hardware: "RTX 5090", cpu: desktopCPU, gpus: []nvidiaGPU{silent}, wantWhy: "reports no power"},

		{name: "integrated GPU of this CPU, RAPL", hardware: "AMD Radeon 890M Graphics", endpoint: loopback, cpu: apuCPU, want: "rapl"},
		{name: "integrated GPU of this CPU, amdgpu sensor", hardware: "Radeon 890M", endpoint: loopback, cpu: apuCPU, noRAPL: true, want: "hwmon"},
		{name: "another integrated GPU", hardware: "Radeon 780M", cpu: apuCPU, wantWhy: "no power sensor on this machine belongs to"},
		{name: "discrete AMD card is not the CPU package", hardware: "AMD Radeon RX 7900 XTX", cpu: desktopCPU, wantWhy: "no power sensor on this machine belongs to"},
		{name: "CPU inference on this CPU", hardware: "Intel Core i9-13900K", cpu: desktopCPU, want: "rapl"},
		{name: "CPU inference never uses the amdgpu sensor", hardware: "Intel Core i9-13900K", cpu: desktopCPU, noRAPL: true, wantWhy: "no readable power sensor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			t.Setenv("ALEX_BASE_URL", tc.endpoint)
			host := fakeSensorHost(t, tc.cpu, tc.gpus...)
			if tc.noRAPL {
				host.rapl = func() (raplDomain, bool) { return raplDomain{}, false }
			}
			// --local is a statement about the route, never about whose sensors to read.
			got, why := selectEnergySensor(TelemetryOpts{Harness: "alex", IsLocalOverride: true, HardwareGPUs: tc.hardware}, host)
			if got.source != tc.want {
				t.Fatalf("source = %q (refusal %q), want %q", got.source, why, tc.want)
			}
			if (why == "") != (tc.want != "") || !strings.Contains(why, tc.wantWhy) {
				t.Fatalf("refusal = %q, want it to contain %q", why, tc.wantWhy)
			}
			if len(got.gpuUUIDs) != len(tc.wantGPUs) {
				t.Fatalf("metered cards = %v, want %v", got.gpuUUIDs, tc.wantGPUs)
			}
			for _, id := range tc.wantGPUs {
				if !got.gpuUUIDs[id] {
					t.Fatalf("metered cards = %v, want %v", got.gpuUUIDs, tc.wantGPUs)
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
		{name: "matching card only", opts: TelemetryOpts{HardwareGPUs: "RTX 5090"}, isLocal: true, wantSource: "nvidia-smi", wantWatts: 400},
		{name: "cloud run stays silent", opts: TelemetryOpts{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnergyEnv(t)
			orig := energyHost
			t.Cleanup(func() { energyHost = orig })
			energyHost = fakeSensorHost(t, apuCPU,
				nvidiaGPU{UUID: "a", Name: "NVIDIA GeForce RTX 5090", Watts: 400},
				nvidiaGPU{UUID: "b", Name: "NVIDIA GeForce GT 1030", Watts: 20})

			m := StartEnergyMonitor(tc.opts, tc.isLocal)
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
			if tc.wantWarn && (!strings.Contains(msg, "energy is unmeasured") || !strings.Contains(msg, "--power-cmd") || !strings.Contains(msg, "--watts")) {
				t.Fatalf("warning does not say what to do: %q", msg)
			}
		})
	}
}

func TestParseNvidiaGPUsAndSum(t *testing.T) {
	gpus := parseNvidiaGPUs("GPU-1, NVIDIA GeForce RTX 5090, 301.50\nGPU-2, NVIDIA T400, [N/A]\n\n")
	if len(gpus) != 2 || gpus[0] != (nvidiaGPU{"GPU-1", "NVIDIA GeForce RTX 5090", 301.5}) || gpus[1].Watts != 0 {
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
	energyHost = fakeSensorHost(t, apuCPU)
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
