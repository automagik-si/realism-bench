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
	"strconv"
	"strings"
	"time"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
)

// Automatic energy sampling reads this machine's sensors, which do not necessarily belong to the
// machine doing the inference. selectEnergySensor therefore accepts only NVIDIA cards that match
// the run's hardware name exactly; in every other case the run is recorded without energy
// (docs/rfc-energy-sensor-ownership.md).

// nvidiaGPU is one card nvidia-smi reports on this machine. A value it does not report is 0.
type nvidiaGPU struct {
	UUID   string
	Name   string
	MemMiB float64
	Watts  float64
}

// sensorHost is this machine's view of itself; tests replace energyHost to fake it.
type sensorHost struct {
	nvidiaGPUs func() []nvidiaGPU
	ownsHost   func(host string) bool
}

var energyHost = sensorHost{nvidiaGPUs: queryNvidiaGPUs, ownsHost: isThisMachine}

// selectEnergySensor returns the UUIDs of the local cards that are the hardware opts names, or
// the reason they are not known to be.
func selectEnergySensor(opts TelemetryOpts, host sensorHost) (uuids map[string]bool, refusal string) {
	hardware := strings.TrimSpace(opts.HardwareGPUs)
	if hardware == "" {
		return nil, "nothing names the hardware doing the inference (a local or loopback endpoint can be a tunnel to another machine)"
	}
	if endpointIsElsewhere(opts, host.ownsHost) {
		return nil, "the inference endpoint is, or may be, on another machine, and only this machine's sensors can be read"
	}
	gpus := host.nvidiaGPUs()
	uuids = map[string]bool{}
	for _, item := range gpuListSeparator.Split(hardware, -1) {
		want, ok := parseNamedGPU(item)
		if !ok {
			return nil, fmt.Sprintf("the hardware name %q does not state a card model and one memory size", hardware)
		}
		found := 0
		for _, g := range gpus {
			if !want.matches(g) {
				continue
			}
			if g.UUID == "" || uuids[g.UUID] {
				return nil, fmt.Sprintf("the run names %q, and one card on this machine would count twice", hardware)
			}
			if g.Watts <= 0 {
				return nil, fmt.Sprintf("nvidia-smi reports no power for %q", g.Name)
			}
			uuids[g.UUID] = true
			found++
		}
		if found != want.count {
			return nil, fmt.Sprintf("the run names %q, and this machine has %d of the %d %q cards", hardware, found, want.count, strings.TrimSpace(item))
		}
	}
	return uuids, ""
}

// namedGPU is one "<count>x <model> <memory>" item of a hardware name.
type namedGPU struct {
	count  int
	model  string // canonicalGPUModel form
	memGiB float64
}

// matches compares model and memory. A card reports slightly less than its nominal size (ECC
// takes up to 1/16 of it), which is less than the gap to the next size a model is sold in.
func (n namedGPU) matches(g nvidiaGPU) bool {
	gib := g.MemMiB / 1024
	return canonicalGPUModel(g.Name) == n.model && gib >= n.memGiB*0.92 && gib <= n.memGiB*1.02
}

var (
	// A bare "+" or "&" is left alone: the unsplit name then matches no card.
	gpuListSeparator = regexp.MustCompile(`\s+\+\s+|\s*,\s*`)
	gpuCountPrefix   = regexp.MustCompile(`^(\d+)\s*x\s*`)
	gpuMemory        = regexp.MustCompile(`\b(\d+)\s*g(?:i?b)?\b`)
	nonAlphanumeric  = regexp.MustCompile(`[^a-z0-9]+`)
	// gpuNameNoise holds words that do not tell two cards apart. Any other word does, so a
	// variant (Ti, SUPER, Max-Q, Laptop, Server, SXM4, ...) is a different card.
	gpuNameNoise = regexp.MustCompile(`^(?:nvidia|geforce|workstation|edition|generation|vram|hbm\d?e?|gddr\d?x?)$`)
)

func parseNamedGPU(item string) (namedGPU, bool) {
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(item)), "×", "x")
	n := namedGPU{count: 1}
	if m := gpuCountPrefix.FindStringSubmatch(s); m != nil {
		n.count, _ = strconv.Atoi(m[1])
		s = s[len(m[0]):]
	}
	mem := gpuMemory.FindAllStringSubmatch(s, -1)
	if len(mem) != 1 {
		return namedGPU{}, false
	}
	n.memGiB, _ = strconv.ParseFloat(mem[0][1], 64)
	n.model = canonicalGPUModel(s)
	return n, n.count > 0 && n.memGiB > 0 && n.model != ""
}

// canonicalGPUModel reduces a card name to its model: "NVIDIA RTX PRO 6000 Blackwell Workstation
// Edition" becomes "rtxpro6000blackwell".
func canonicalGPUModel(name string) string {
	var b strings.Builder
	for _, w := range nonAlphanumeric.Split(gpuMemory.ReplaceAllString(strings.ToLower(name), " "), -1) {
		if !gpuNameNoise.MatchString(w) {
			b.WriteString(w)
		}
	}
	return b.String()
}

// endpointIsElsewhere reports whether the harness configuration shows the model being reached, or
// possibly being reached, on another machine. False never means local: a loopback endpoint can be
// a tunnel.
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
		urls = append(urls, ompBaseURLs(opts.Profile, opts.Model)...)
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
		_, _, u, ok := harness.ResolveQwenActiveEndpoint(model, *settings)
		if !ok { // a hosted default, or settings that cannot be resolved
			return true
		}
		urls = append(urls, u)
	}
	for _, u := range urls {
		if strings.TrimSpace(u) == "" {
			continue
		}
		// A URL that cannot be read, such as an unresolved ${VAR}, may point anywhere.
		if p, ok := parseWHATWGHTTPURL(u); !ok || !ownsHost(p.Host) {
			return true
		}
	}
	return false
}

// ompBaseURLs returns the base URLs omp may use for model, from the profile's models.yml or the
// default one. omp takes "<provider>/<model>" literally and matches anything else loosely, so
// without a provider listed in the file every URL in it is a candidate.
func ompBaseURLs(profile, model string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(home, ".omp")
	if profile != "" {
		dir = filepath.Join(dir, "profiles", profile)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "agent", "models.yml"))
	if err != nil {
		return nil
	}
	var all []string
	byProvider := map[string][]string{}
	provider := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line, _, _ = strings.Cut(line, " #")
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		key = strings.Trim(strings.TrimPrefix(key, "- "), `"'`)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if value == "" && len(line)-len(strings.TrimLeft(line, " ")) == 2 {
			provider = key
		}
		if key == "baseUrl" && value != "" {
			all = append(all, value)
			byProvider[provider] = append(byProvider[provider], value)
		}
	}
	name, _, qualified := strings.Cut(model, "/")
	if urls := byProvider[name]; qualified && len(urls) > 0 {
		return urls
	}
	return all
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
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid,name,memory.total,power.draw", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	return parseNvidiaGPUs(string(out))
}

func parseNvidiaGPUs(csv string) []nvidiaGPU {
	var gpus []nvidiaGPU
	for _, ln := range strings.Split(csv, "\n") {
		f := strings.Split(ln, ",")
		if len(f) != 4 {
			continue
		}
		num := func(s string) float64 { // "[N/A]" and the like become 0
			v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
			return v
		}
		gpus = append(gpus, nvidiaGPU{UUID: strings.TrimSpace(f[0]), Name: strings.TrimSpace(f[1]), MemMiB: num(f[2]), Watts: num(f[3])})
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

// WarnIfUnmeasured tells the operator that a local run has no energy reading and how to get one.
// It prints nothing for a measured run or for one that never counted as local.
func (m *EnergyMonitor) WarnIfUnmeasured(w io.Writer) {
	if m == nil || m.unmeasured == "" {
		return
	}
	fmt.Fprintf(w, "WARN: energy is unmeasured: %s.\n"+
		"      Only NVIDIA cards are read automatically. To record energy here, pass --power-cmd \"<command that prints the inference hardware's watts>\" or --watts <average watts>.\n", m.unmeasured)
}
