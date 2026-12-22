package runner

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
)

// Automatic energy sampling reads the sensors of the machine this process runs on, which is not
// necessarily the machine doing the inference. selectEnergySensor therefore accepts a sensor only
// when the run names its inference hardware and that name matches the sensor's own device; in
// every other case the run is recorded without energy (docs/rfc-energy-sensor-ownership.md).

// nvidiaGPU is one card nvidia-smi reports on this machine. Watts is 0 when it reports no power.
type nvidiaGPU struct {
	UUID  string
	Name  string
	Watts float64
}

// raplDomain is the energy counter of this machine's only CPU package.
type raplDomain struct {
	path    string
	startUJ uint64
	maxUJ   uint64
}

// sensorHost is this machine's view of its own sensors; tests replace energyHost to fake it.
type sensorHost struct {
	nvidiaGPUs func() []nvidiaGPU
	cpuModel   func() string
	rapl       func() (raplDomain, bool)
	// amdgpuPowerFile returns the power file of this machine's only amdgpu device.
	amdgpuPowerFile func() (string, bool)
	ownsHost        func(host string) bool
}

var energyHost = sensorHost{
	nvidiaGPUs:      queryNvidiaGPUs,
	cpuModel:        func() string { return DetectHardware().CPU },
	rapl:            readLinuxRAPL,
	amdgpuPowerFile: findAMDGPUPowerFile,
	ownsHost:        isThisMachine,
}

// energySensor is an automatic sensor proven to measure the run's inference hardware.
type energySensor struct {
	source    string          // "nvidia-smi" | "rapl" | "hwmon"
	gpuUUIDs  map[string]bool // nvidia-smi: the cards the run names, and no others
	rapl      raplDomain
	hwmonPath string
}

// selectEnergySensor returns the sensor that measures the hardware opts names, or the reason no
// sensor on this machine is known to.
func selectEnergySensor(opts TelemetryOpts, host sensorHost) (sensor energySensor, refusal string) {
	hardware := strings.TrimSpace(opts.HardwareGPUs)
	if hardware == "" {
		return energySensor{}, "nothing names the hardware doing the inference (a local or loopback endpoint can be a tunnel to another machine)"
	}
	if endpointIsElsewhere(opts, host.ownsHost) {
		return energySensor{}, "the inference endpoint is on another machine, and only this machine's sensors can be read"
	}
	named, ok := parseNamedGPUs(hardware)
	if !ok {
		return energySensor{}, fmt.Sprintf("the hardware name %q does not identify a device model", hardware)
	}

	gpus := host.nvidiaGPUs()
	uuids := map[string]bool{}
	matchedAll := true
	for _, want := range named {
		var found []nvidiaGPU
		for _, g := range gpus {
			if want.matches(g.Name) {
				found = append(found, g)
			}
		}
		if len(found) == 0 {
			matchedAll = false
			break
		}
		if len(found) != want.count {
			return energySensor{}, fmt.Sprintf("the run names %q but this machine has %d matching cards, so the ones in use are unknown", hardware, len(found))
		}
		for _, g := range found {
			if g.Watts <= 0 {
				return energySensor{}, fmt.Sprintf("nvidia-smi reports no power for %q", g.Name)
			}
			uuids[g.UUID] = true
		}
	}
	if matchedAll {
		return energySensor{source: "nvidia-smi", gpuUUIDs: uuids}, ""
	}

	// RAPL and the amdgpu sensor of an APU measure the CPU package, so they belong to the run only
	// when it names that CPU or the graphics the CPU's own model string says it contains.
	if len(named) == 1 && named[0].count == 1 && cpuModelContains(host.cpuModel(), hardware) {
		if d, ok := host.rapl(); ok {
			return energySensor{source: "rapl", rapl: d}, ""
		}
		if strings.Contains(strings.ToLower(hardware), "radeon") {
			if p, ok := host.amdgpuPowerFile(); ok {
				return energySensor{source: "hwmon", hwmonPath: p}, ""
			}
		}
		return energySensor{}, fmt.Sprintf("this machine has no readable power sensor for %q", hardware)
	}
	return energySensor{}, fmt.Sprintf("the run names %q, which no power sensor on this machine belongs to", hardware)
}

// namedGPU is one "<count>x <model> <memory>" item of a hardware name.
type namedGPU struct {
	count int
	model string // canonicalGPUModel form
	memGB string // "" when the name does not say
}

func (n namedGPU) matches(sensorName string) bool {
	model, mem := canonicalGPUModel(sensorName)
	return model == n.model && (mem == "" || n.memGB == "" || mem == n.memGB)
}

var (
	gpuListSeparator = regexp.MustCompile(`\s*[+,;&]\s*|\s+and\s+`)
	gpuCountPrefix   = regexp.MustCompile(`^(\d+)\s*x\s*`)
	gpuMemory        = regexp.MustCompile(`\b(\d+)\s*(?:gb|gib)\b`)
	nonAlphanumeric  = regexp.MustCompile(`[^a-z0-9]+`)
	// gpuNameNoise holds words that do not tell two cards apart. Variant words (Ti, SUPER, Max-Q,
	// Laptop, Server, Ada, SXM4, ...) are deliberately absent: a different variant is a mismatch.
	gpuNameNoise = regexp.MustCompile(`^(?:nvidia|geforce|tesla|gpus?|graphics|card|edition|workstation|generation|vram|hbm\d?e?|gddr\d?x?)$`)
)

// parseNamedGPUs parses a recipe's hardware name, such as "2x NVIDIA GeForce RTX 5090 32GB". It
// fails when any item lacks a model number, so a vague name never matches a sensor.
func parseNamedGPUs(hardware string) ([]namedGPU, bool) {
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(hardware)), "×", "x")
	var out []namedGPU
items:
	for _, item := range gpuListSeparator.Split(s, -1) {
		count := 1
		if m := gpuCountPrefix.FindStringSubmatch(item); m != nil {
			n, err := strconv.Atoi(m[1])
			if err != nil || n < 1 {
				return nil, false
			}
			count = n
			item = item[len(m[0]):]
		}
		model, mem := canonicalGPUModel(item)
		if !strings.ContainsAny(model, "0123456789") {
			return nil, false
		}
		for i := range out {
			if out[i].model == model && out[i].memGB == mem {
				out[i].count += count
				continue items
			}
		}
		out = append(out, namedGPU{count: count, model: model, memGB: mem})
	}
	return out, true
}

// canonicalGPUModel reduces a card name to its model ("NVIDIA RTX PRO 6000 Blackwell Workstation
// Edition" becomes "rtxpro6000blackwell") and the memory size it states, if any.
func canonicalGPUModel(name string) (model, memGB string) {
	s := strings.ToLower(name)
	if m := gpuMemory.FindStringSubmatch(s); m != nil {
		memGB = m[1]
		s = gpuMemory.ReplaceAllString(s, " ")
	}
	var b strings.Builder
	for _, w := range nonAlphanumeric.Split(s, -1) {
		if !gpuNameNoise.MatchString(w) {
			b.WriteString(w)
		}
	}
	return b.String(), memGB
}

// cpuModelContains reports whether the CPU's model string ("AMD Ryzen AI 9 HX 370 w/ Radeon
// 890M") contains the named hardware as consecutive whole words.
func cpuModelContains(cpu, hardware string) bool {
	words := func(s string) string {
		s = strings.NewReplacer("(r)", " ", "(tm)", " ").Replace(strings.ToLower(s))
		return " " + strings.TrimSpace(nonAlphanumeric.ReplaceAllString(s, " ")) + " "
	}
	h := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(hardware)), "×", "x")
	h = words(gpuMemory.ReplaceAllString(gpuCountPrefix.ReplaceAllString(h, ""), " "))
	for _, noise := range []string{" graphics ", " gpu ", " igpu "} {
		h = strings.ReplaceAll(h, noise, " ")
	}
	c := words(cpu)
	// "AMD Radeon 890M" names the vendor, which the CPU string states elsewhere.
	return strings.Contains(c, h) || (strings.HasPrefix(h, " amd ") && strings.Contains(c, " amd ") && strings.Contains(c, h[len(" amd"):]))
}

// endpointIsElsewhere reports whether the harness configuration shows the model being reached on
// another machine. False means unknown, never local: a loopback endpoint can be a tunnel.
func endpointIsElsewhere(opts TelemetryOpts, ownsHost func(string) bool) bool {
	urls := []string{ResolveExplicitMetricsURL(opts.VLLMMetricsURL)}
	switch strings.ToLower(strings.TrimSpace(opts.Harness)) {
	case "alex", "alex-harness":
		urls = append(urls, os.Getenv("ALEX_BASE_URL"))
	case "claude":
		urls = append(urls, os.Getenv("ANTHROPIC_BASE_URL"))
	case "codex":
		urls = append(urls, os.Getenv("OPENAI_BASE_URL"))
	case "omp":
		if opts.Profile != "" {
			if u, ok := findOmpProfileBaseURL(opts.Profile); ok {
				urls = append(urls, u)
			}
		}
	case "qwen", "qwen-code":
		settings := opts.QwenSettings
		if settings == nil {
			loaded, _ := harness.LoadEffectiveQwenSettings(opts.WorkDir)
			settings = &loaded
		}
		model := opts.Model
		if opts.RawModelSet {
			model = opts.RawModel
		}
		authType, _, u, ok := harness.ResolveQwenActiveEndpoint(model, *settings)
		if authType == "qwen-oauth" || authType == "qwen-subscription" {
			return true
		}
		if ok {
			urls = append(urls, u)
		}
	}
	for _, u := range urls {
		if p, ok := parseWHATWGHTTPURL(u); ok && !ownsHost(p.Host) {
			return true
		}
	}
	return false
}

// isThisMachine reports whether host (canonical, from parseWHATWGHTTPURL) is this machine as far
// as its name or address tells. Other names are not resolved: they count as another machine.
func isThisMachine(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		name, herr := os.Hostname()
		name = strings.ToLower(name)
		return herr == nil && name != "" && (host == name || host == name+".local")
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsUnspecified() {
		return true
	}
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range ifaces {
		if p, perr := netip.ParsePrefix(a.String()); perr == nil && p.Addr().Unmap() == addr {
			return true
		}
	}
	return false
}

func queryNvidiaGPUs() []nvidiaGPU {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid,name,power.draw", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	return parseNvidiaGPUs(string(out))
}

func parseNvidiaGPUs(csv string) []nvidiaGPU {
	var gpus []nvidiaGPU
	for _, ln := range strings.Split(csv, "\n") {
		f := strings.Split(ln, ",")
		if len(f) != 3 {
			continue
		}
		w, _ := parseWattsSum(f[2])
		gpus = append(gpus, nvidiaGPU{UUID: strings.TrimSpace(f[0]), Name: strings.TrimSpace(f[1]), Watts: w})
	}
	return gpus
}

// sumNvidiaWatts adds the draw of the selected cards. It fails if any of them has no reading, so
// a partial sum is never recorded as the whole.
func sumNvidiaWatts(gpus []nvidiaGPU, uuids map[string]bool) (float64, bool) {
	var sum float64
	n := 0
	for _, g := range gpus {
		if uuids[g.UUID] && g.Watts > 0 {
			sum += g.Watts
			n++
		}
	}
	return sum, n > 0 && n == len(uuids)
}

// readLinuxRAPL returns the package energy counter. It fails on a machine with several CPU
// packages, because one counter would then cover only part of the run.
func readLinuxRAPL() (raplDomain, bool) {
	if runtime.GOOS != "linux" {
		return raplDomain{}, false
	}
	dirs, _ := filepath.Glob("/sys/class/powercap/*-rapl:*")
	var pkgs []string
	for _, d := range dirs {
		if name, err := os.ReadFile(filepath.Join(d, "name")); err == nil && strings.HasPrefix(string(name), "package-") {
			pkgs = append(pkgs, d)
		}
	}
	if len(pkgs) != 1 {
		return raplDomain{}, false
	}
	p := filepath.Join(pkgs[0], "energy_uj")
	raw, err := os.ReadFile(p)
	if err != nil {
		return raplDomain{}, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return raplDomain{}, false
	}
	var maxV uint64
	if mraw, err := os.ReadFile(filepath.Join(pkgs[0], "max_energy_range_uj")); err == nil {
		maxV, _ = strconv.ParseUint(strings.TrimSpace(string(mraw)), 10, 64)
	}
	return raplDomain{path: p, startUJ: v, maxUJ: maxV}, true
}

// findAMDGPUPowerFile returns the power file of the amdgpu device when there is exactly one, since
// sysfs does not say which of several is the integrated one.
func findAMDGPUPowerFile() (string, bool) {
	if runtime.GOOS != "linux" {
		return "", false
	}
	names, _ := filepath.Glob("/sys/class/hwmon/hwmon*/name")
	var devices []string
	for _, n := range names {
		if raw, err := os.ReadFile(n); err == nil && strings.TrimSpace(string(raw)) == "amdgpu" {
			devices = append(devices, filepath.Dir(n))
		}
	}
	if len(devices) != 1 {
		return "", false
	}
	for _, f := range []string{"power1_average", "power1_input"} {
		p := filepath.Join(devices[0], f)
		if _, ok := readMicrowatts(p); ok {
			return p, true
		}
	}
	return "", false
}

func readMicrowatts(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	uw, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil || uw <= 0 {
		return 0, false
	}
	return uw / 1e6, true
}

// WarnIfUnmeasured tells the operator that a local run has no energy reading and how to get one.
// It prints nothing for a measured run or for one that never counted as local.
func (m *EnergyMonitor) WarnIfUnmeasured(w io.Writer) {
	if m == nil || m.unmeasured == "" {
		return
	}
	fmt.Fprintf(w, "WARN: energy is unmeasured: %s.\n"+
		"      To record it, pass --power-cmd \"<command that prints the inference hardware's watts>\" or --watts <average watts>.\n", m.unmeasured)
}
