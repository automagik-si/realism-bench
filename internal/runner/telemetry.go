package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/automagik-si/realism-bench/v2/internal/harness"
	"github.com/automagik-si/realism-bench/v2/internal/runstore"
	"github.com/automagik-si/realism-bench/v2/internal/tasks"
)

const (
	DefaultKWhRateUSD       = 0.15
	maxMetricsBodyBytes     = 2 << 20  // 2 MiB hard cap for Prometheus /metrics exposition
	maxQwenSessionFileBytes = 64 << 20 // 64 MiB cap for Qwen JSONL reads
)

var (
	cgnatPrefix             = netip.MustParsePrefix("100.64.0.0/10")
	unresolvedEnvVarPattern = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+)\})`)
	whatwgIDNAProfile       = idna.New(
		idna.MapForLookup(),
		idna.Transitional(false),
		idna.StrictDomainName(false),
		idna.VerifyDNSLength(false),
		idna.CheckHyphens(false),
		idna.BidiRule(),
	)
)

// TelemetryOpts configures optional cost, token, and power measurement for a run.
type TelemetryOpts struct {
	Harness           string
	Profile           string
	Model             string
	RawModel          string
	RawModelSet       bool
	OrchestratorModel string
	WorkerModel       string
	VerifierModel     string
	WorkDir           string
	QwenRuntimeDir    string
	QwenRuntimeDirs   []string
	IsLocalOverride   bool
	ManualCostUSD     float64
	PowerCmd          string
	ManualWatts       float64
	KWhRateUSD        float64
	VLLMMetricsURL    string
}

// EnergyMonitor samples GPU/SoC power draw in the background during an agent run
// and integrates total electrical energy (Wh).
type EnergyMonitor struct {
	mu       sync.Mutex
	source   string
	powerCmd string
	kwhRate  float64
	manualW  float64

	startTime  time.Time
	lastSample time.Time
	energyWh   float64
	wattSum    float64
	peakWatts  float64
	samples    int

	raplPath    string
	raplStartUJ uint64
	raplMaxUJ   uint64

	stopCh chan struct{}
	doneCh chan struct{}
}

// StartEnergyMonitor begins background power sampling if local energy tracking is active
// (explicit power-cmd/watts, or running a local model with local nvidia-smi / RAPL / hwmon).
func StartEnergyMonitor(opts TelemetryOpts, isLocal bool) *EnergyMonitor {
	kwh := opts.KWhRateUSD
	if kwh <= 0 {
		if v := strings.TrimSpace(os.Getenv("REALISM_BENCH_KWH_RATE")); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
				kwh = f
			}
		}
	}
	if kwh <= 0 {
		kwh = DefaultKWhRateUSD
	}

	powerCmd := strings.TrimSpace(opts.PowerCmd)
	if powerCmd == "" {
		powerCmd = strings.TrimSpace(os.Getenv("REALISM_BENCH_POWER_CMD"))
	}

	m := &EnergyMonitor{
		powerCmd:  powerCmd,
		kwhRate:   kwh,
		manualW:   opts.ManualWatts,
		startTime: time.Now(),
	}

	if powerCmd != "" {
		m.source = "power-cmd"
	} else if opts.ManualWatts > 0 {
		m.source = "manual"
		return m
	} else if !isLocal {
		// Only auto-sample host GPU/CPU energy when running a local model (or when explicitly asked).
		return nil
	} else if hasLocalNvidiaPower() {
		m.source = "nvidia-smi"
	} else if p, startUJ, maxUJ, ok := readLinuxRAPL(); ok {
		m.source = "rapl"
		m.raplPath = p
		m.raplStartUJ = startUJ
		m.raplMaxUJ = maxUJ
		return m
	} else if _, ok := readLinuxHwmonWatts(); ok {
		m.source = "hwmon"
	} else {
		return nil
	}

	m.stopCh = make(chan struct{})
	m.doneCh = make(chan struct{})
	m.lastSample = m.startTime

	// Take initial reading synchronously
	if w, ok := m.sampleWatts(); ok {
		m.recordSample(w, time.Now())
	}

	interval := 750 * time.Millisecond
	if m.source == "power-cmd" {
		interval = 1500 * time.Millisecond
	}

	go func() {
		defer close(m.doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				if w, ok := m.sampleWatts(); ok {
					m.recordSample(w, time.Now())
				}
				return
			case now := <-ticker.C:
				if w, ok := m.sampleWatts(); ok {
					m.recordSample(w, now)
				}
			}
		}
	}()
	return m
}

// Stop halts background sampling and returns the integrated EnergyInfo (or nil if no valid reading).
func (m *EnergyMonitor) Stop(wallS float64) *runstore.EnergyInfo {
	if m == nil {
		return nil
	}
	if m.stopCh != nil {
		close(m.stopCh)
		<-m.doneCh
	}
	if wallS <= 0 {
		wallS = time.Since(m.startTime).Seconds()
	}

	switch m.source {
	case "manual":
		if m.manualW <= 0 || wallS <= 0 {
			return nil
		}
		wh := (m.manualW * wallS) / 3600.0
		return &runstore.EnergyInfo{
			EnergyWh:       round3(wh),
			AvgWatts:       round1(m.manualW),
			PeakWatts:      round1(m.manualW),
			Samples:        1,
			KWhRateUSD:     m.kwhRate,
			ElectricityUSD: round5((wh / 1000.0) * m.kwhRate),
			Source:         "manual",
		}

	case "rapl":
		if raw, err := os.ReadFile(m.raplPath); err == nil {
			if endUJ, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil {
				var diffUJ uint64
				if endUJ >= m.raplStartUJ {
					diffUJ = endUJ - m.raplStartUJ
				} else if m.raplMaxUJ > m.raplStartUJ {
					diffUJ = (m.raplMaxUJ - m.raplStartUJ) + endUJ
				}
				if diffUJ > 0 && wallS > 0 {
					joules := float64(diffUJ) / 1e6
					wh := joules / 3600.0
					avgW := joules / wallS
					return &runstore.EnergyInfo{
						EnergyWh:       round3(wh),
						AvgWatts:       round1(avgW),
						PeakWatts:      round1(avgW),
						Samples:        2,
						KWhRateUSD:     m.kwhRate,
						ElectricityUSD: round5((wh / 1000.0) * m.kwhRate),
						Source:         "rapl",
					}
				}
			}
		}
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.samples == 0 {
		return nil
	}
	avgW := m.wattSum / float64(m.samples)
	wh := m.energyWh
	if wh <= 0 && wallS > 0 && avgW > 0 {
		wh = (avgW * wallS) / 3600.0
	}
	return &runstore.EnergyInfo{
		EnergyWh:       round3(wh),
		AvgWatts:       round1(avgW),
		PeakWatts:      round1(m.peakWatts),
		Samples:        m.samples,
		KWhRateUSD:     m.kwhRate,
		ElectricityUSD: round5((wh / 1000.0) * m.kwhRate),
		Source:         m.source,
	}
}

func (m *EnergyMonitor) recordSample(w float64, now time.Time) {
	if w <= 0 || math.IsNaN(w) || math.IsInf(w, 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dt := now.Sub(m.lastSample).Seconds()
	if dt > 0 && m.samples > 0 {
		m.energyWh += (w * dt) / 3600.0
	}
	m.lastSample = now
	m.wattSum += w
	m.samples++
	if w > m.peakWatts {
		m.peakWatts = w
	}
}

func (m *EnergyMonitor) sampleWatts() (float64, bool) {
	switch m.source {
	case "power-cmd":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "sh", "-c", m.powerCmd).Output()
		if err != nil {
			return 0, false
		}
		return parseWattsSum(string(out))
	case "nvidia-smi":
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=power.draw", "--format=csv,noheader,nounits").Output()
		if err != nil {
			return 0, false
		}
		return parseWattsSum(string(out))
	case "hwmon":
		return readLinuxHwmonWatts()
	}
	return 0, false
}

// parseWattsSum extracts and sums numeric watt readings from newline/comma-separated text.
func parseWattsSum(raw string) (float64, bool) {
	var sum float64
	found := false
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ' ' || r == '\t'
	}) {
		clean := strings.TrimSuffix(strings.TrimSpace(field), "W")
		clean = strings.TrimSuffix(clean, "w")
		v, err := strconv.ParseFloat(clean, 64)
		if err == nil && v > 0 && v < 10000 {
			sum += v
			found = true
		}
	}
	return sum, found
}

func hasLocalNvidiaPower() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=power.draw", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return false
	}
	_, ok := parseWattsSum(string(out))
	return ok
}

func readLinuxRAPL() (path string, uj uint64, maxUJ uint64, ok bool) {
	if runtime.GOOS != "linux" {
		return "", 0, 0, false
	}
	candidates := []string{
		"/sys/class/powercap/intel-rapl:0/energy_uj",
		"/sys/class/powercap/amd-rapl:0/energy_uj",
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			continue
		}
		maxPath := filepath.Join(filepath.Dir(p), "max_energy_range_uj")
		var maxV uint64
		if mraw, err := os.ReadFile(maxPath); err == nil {
			maxV, _ = strconv.ParseUint(strings.TrimSpace(string(mraw)), 10, 64)
		}
		return p, v, maxV, true
	}
	return "", 0, 0, false
}

func readLinuxHwmonWatts() (float64, bool) {
	if runtime.GOOS != "linux" {
		return 0, false
	}
	matches, _ := filepath.Glob("/sys/class/hwmon/hwmon*/power1_average")
	if len(matches) == 0 {
		matches, _ = filepath.Glob("/sys/class/hwmon/hwmon*/power1_input")
	}
	var sum float64
	found := false
	for _, p := range matches {
		nameRaw, _ := os.ReadFile(filepath.Join(filepath.Dir(p), "name"))
		name := strings.ToLower(strings.TrimSpace(string(nameRaw)))
		if !strings.Contains(name, "amdgpu") && !strings.Contains(name, "nouveau") && !strings.Contains(name, "k10temp") && !strings.Contains(name, "coretemp") && !strings.Contains(name, "zenpower") {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		uw, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err == nil && uw > 0 {
			sum += uw / 1e6 // microwatts -> watts
			found = true
		}
	}
	return sum, found
}

// ResolveEndpointLocality checks whether the harness/profile/model points to a local inference
// endpoint or an explicitly verified remote endpoint, returning (isLocal, explicitRemote, metricsURL).
func ResolveEndpointLocality(opts TelemetryOpts) (isLocal bool, explicitRemote bool, metricsURL string) {
	h := strings.ToLower(strings.TrimSpace(opts.Harness))
	var settings harness.QwenSettings
	if h == "qwen" || h == "qwen-code" {
		var err error
		settings, err = harness.LoadEffectiveQwenSettings(opts.WorkDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, false, ""
		}
	}
	return ResolveEndpointLocalityWithSettings(opts, settings)
}

// ResolveExplicitMetricsURL returns the highest-precedence explicitly configured Prometheus
// /metrics URL from CLI flag or environment aliases, or "" if none is set.
func ResolveExplicitMetricsURL(flagVal string) string {
	for _, v := range []string{
		flagVal,
		os.Getenv("REALISM_BENCH_METRICS_URL"),
		os.Getenv("REALISM_BENCH_VLLM_METRICS"),
		os.Getenv("LMARK_VLLM_METRICS"),
		os.Getenv("REALISM_VLLM_METRICS"),
	} {
		if trimmed := TrimWHATWGURLSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ResolveEndpointLocalityWithSettings resolves endpoint locality using a pre-loaded QwenSettings
// snapshot (for qwen/qwen-code harnesses) so callers such as runner.Execute read settings.json once.
func ResolveEndpointLocalityWithSettings(opts TelemetryOpts, settings harness.QwenSettings) (isLocal bool, explicitRemote bool, metricsURL string) {
	h := strings.ToLower(strings.TrimSpace(opts.Harness))
	if (h == "qwen" || h == "qwen-code") && settings.LoadErr != nil {
		return false, false, ""
	}
	if explicit := ResolveExplicitMetricsURL(opts.VLLMMetricsURL); explicit != "" {
		metricsURL = CanonicalMetricsURL(explicit)
	}
	powerCmd := strings.TrimSpace(opts.PowerCmd)
	if powerCmd == "" {
		powerCmd = strings.TrimSpace(os.Getenv("REALISM_BENCH_POWER_CMD"))
	}
	if opts.IsLocalOverride || powerCmd != "" || opts.ManualWatts > 0 || metricsURL != "" {
		return true, false, metricsURL
	}

	if h == "qwen" || h == "qwen-code" {
		reqModel := opts.Model
		if opts.RawModelSet {
			reqModel = opts.RawModel
		}
		authType, _, baseURL, hasBaseURL := harness.ResolveQwenActiveEndpoint(reqModel, settings)
		if authType == "qwen-oauth" || authType == "qwen-subscription" {
			return false, true, ""
		}
		if hasBaseURL {
			if valid, local := classifyEndpointURL(baseURL); valid {
				if local {
					return true, false, deriveMetricsURL(baseURL)
				}
				return false, true, ""
			}
			return false, false, ""
		}
		if runstore.ModelHintsLocal(reqModel) {
			return true, false, ""
		}
		return false, false, ""
	}

	if runstore.ModelHintsLocal(opts.Model) {
		// Also try to discover harness baseUrl for local metrics scraping
		if h == "alex" || h == "alex-harness" {
			if baseURL := TrimWHATWGURLSpace(os.Getenv("ALEX_BASE_URL")); baseURL != "" && isLocalBaseURL(baseURL) {
				return true, false, deriveMetricsURL(baseURL)
			}
		}
		if h == "omp" && opts.Profile != "" {
			if baseURL, ok := findOmpProfileBaseURL(opts.Profile); ok && isLocalBaseURL(baseURL) {
				return true, false, deriveMetricsURL(baseURL)
			}
		}
		return true, false, ""
	}
	if h == "alex" || h == "alex-harness" {
		if baseURL := TrimWHATWGURLSpace(os.Getenv("ALEX_BASE_URL")); baseURL != "" && isLocalBaseURL(baseURL) {
			return true, false, deriveMetricsURL(baseURL)
		}
	}
	if h == "omp" && opts.Profile != "" {
		if baseURL, ok := findOmpProfileBaseURL(opts.Profile); ok && isLocalBaseURL(baseURL) {
			return true, false, deriveMetricsURL(baseURL)
		}
	}
	return false, false, ""
}

// DetectLocalEndpoint checks whether the harness/profile/model points to a local inference endpoint
// and returns (isLocal, optional Prometheus /metrics URL for vLLM, SGLang, or llama.cpp).
func DetectLocalEndpoint(opts TelemetryOpts) (bool, string) {
	isLocal, _, metricsURL := ResolveEndpointLocality(opts)
	return isLocal, metricsURL
}

func findOmpProfileBaseURL(profile string) (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	p := filepath.Join(home, ".omp", "profiles", profile, "agent", "models.yml")
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "baseUrl:") {
			v := strings.TrimSpace(strings.TrimPrefix(trim, "baseUrl:"))
			v = strings.Trim(v, `"'`)
			if v != "" {
				return v, true
			}
		}
	}
	return "", false
}

func isWHATWGNumber(part string) bool {
	if part == "" {
		return false
	}
	if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
		for i := 2; i < len(part); i++ {
			c := part[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(part); i++ {
		if part[i] < '0' || part[i] > '9' {
			return false
		}
	}
	return true
}

func parseWHATWGIPv4Number(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	base := 10
	digits := part
	if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
		base = 16
		digits = part[2:]
		if digits == "" {
			return 0, true
		}
	} else if len(part) >= 2 && part[0] == '0' {
		base = 8
		digits = part[1:]
		for i := 0; i < len(digits); i++ {
			if digits[i] < '0' || digits[i] > '7' {
				return 0, false
			}
		}
	}
	v, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// parseWHATWGIPv4 parses WHATWG URL Standard abbreviated/hex/octal IPv4 hosts (e.g. 127.1,
// 2130706433, 0x7f.1, 0177.0.0.1). When a host ends in a numeric label (or contains empty
// labels) that fails IPv4 validation, invalidNumeric is returned as true so callers reject it
// instead of misclassifying it as a remote DNS name.
func parseWHATWGIPv4(host string) (addr netip.Addr, ok bool, invalidNumeric bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return netip.Addr{}, false, true
	}
	for _, p := range parts {
		if p == "" {
			return netip.Addr{}, false, true
		}
	}
	if !isWHATWGNumber(parts[len(parts)-1]) {
		return netip.Addr{}, false, false
	}
	if len(parts) > 4 {
		return netip.Addr{}, false, true
	}
	nums := make([]uint64, len(parts))
	for i, p := range parts {
		v, valid := parseWHATWGIPv4Number(p)
		if !valid {
			return netip.Addr{}, false, true
		}
		nums[i] = v
	}
	for i := 0; i < len(nums)-1; i++ {
		if nums[i] > 255 {
			return netip.Addr{}, false, true
		}
	}
	maxLast := uint64(1) << (8 * (5 - len(nums)))
	if nums[len(nums)-1] >= maxLast {
		return netip.Addr{}, false, true
	}
	ipv4 := nums[len(nums)-1]
	for i := 0; i < len(nums)-1; i++ {
		ipv4 += nums[i] << (8 * (3 - i))
	}
	var b [4]byte
	b[0] = byte(ipv4 >> 24)
	b[1] = byte(ipv4 >> 16)
	b[2] = byte(ipv4 >> 8)
	b[3] = byte(ipv4)
	return netip.AddrFrom4(b), true, false
}

func isLocalIPAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || cgnatPrefix.Contains(addr)
}

func hasWHATWGForbiddenHostCodePoint(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0x00 || c == '\t' || c == '\n' || c == '\r' || c == ' ' {
			return true
		}
		switch c {
		case '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|':
			return true
		}
	}
	return false
}

func hasWHATWGForbiddenDomainCodePoint(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return true
		}
		switch c {
		case '#', '%', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|', '$', '{', '}':
			return true
		}
	}
	return false
}

func formatEndpointHostPort(host, port string) string {
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// canonicalizeEndpointPort validates portStr (empty or decimal 1..65535), strips leading zeros
// matching WHATWG URL canonicalization, and omits default ports (:80 for http, :443 for https).
func canonicalizeEndpointPort(scheme, portStr string) (string, bool) {
	if portStr == "" {
		return "", true
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return "", false
		}
	}
	trimmed := strings.TrimLeft(portStr, "0")
	if trimmed == "" {
		return "", false
	}
	port, err := strconv.Atoi(trimmed)
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	if (scheme == "http" && port == 80) || (scheme == "https" && port == 443) {
		return "", true
	}
	return strconv.Itoa(port), true
}

const upperHexDigits = "0123456789ABCDEF"

// TrimWHATWGURLSpace trims ONLY leading and trailing ASCII C0 control bytes and ASCII space
// (<= 0x20), matching WHATWG URL Standard preprocessing without stripping Unicode whitespace
// such as U+00A0 (nonbreaking space).
func TrimWHATWGURLSpace(s string) string {
	return trimWHATWGC0AndSpace(s)
}

func trimWHATWGC0AndSpace(s string) string {
	start := 0
	for start < len(s) && s[start] <= 0x20 {
		start++
	}
	end := len(s)
	for end > start && s[end-1] <= 0x20 {
		end--
	}
	return s[start:end]
}

func stripWHATWGTabsAndNewlines(s string) string {
	if !strings.ContainsAny(s, "\t\n\r") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func shouldPercentEncodeWHATWGPathByte(c byte) bool {
	if c <= 0x20 || c >= 0x7F {
		return true
	}
	switch c {
	case '"', '#', '<', '>', '?', '`', '{', '}':
		return true
	}
	return false
}

func shouldPercentEncodeWHATWGSpecialQueryByte(c byte) bool {
	if c <= 0x20 || c >= 0x7F {
		return true
	}
	switch c {
	case '"', '#', '<', '>', '\'':
		return true
	}
	return false
}

func shouldPercentEncodeWHATWGUserInfoByte(c byte) bool {
	if shouldPercentEncodeWHATWGPathByte(c) {
		return true
	}
	switch c {
	case '/', ':', ';', '=', '@', '[', '\\', ']', '^', '|':
		return true
	}
	return false
}

func percentEncodeWHATWG(s string, shouldEncode func(byte) bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if shouldEncode(c) {
			b.WriteByte('%')
			b.WriteByte(upperHexDigits[c>>4])
			b.WriteByte(upperHexDigits[c&0x0F])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// encodeWHATWGPathSegment percent-encodes raw bytes in a single path segment using the exact
// WHATWG URL Standard §4.3 path percent-encode set, passing '|', '^', valid %XX escapes, and
// literal lone '%' through unchanged to match Node v22 new URL(...).
func encodeWHATWGPathSegment(seg string) string {
	return percentEncodeWHATWG(seg, shouldPercentEncodeWHATWGPathByte)
}

// encodeWHATWGSpecialQuery percent-encodes raw bytes in an HTTP(S) query string using the exact
// WHATWG URL Standard §4.3 special-query percent-encode set.
func encodeWHATWGSpecialQuery(rawQuery string) string {
	return percentEncodeWHATWG(rawQuery, shouldPercentEncodeWHATWGSpecialQueryByte)
}

func encodeWHATWGUserInfo(rawUserInfo string) (prefix string, ui *url.Userinfo) {
	if rawUserInfo == "" {
		return "", nil
	}
	if colon := strings.IndexByte(rawUserInfo, ':'); colon >= 0 {
		rawUser := rawUserInfo[:colon]
		rawPass := rawUserInfo[colon+1:]
		if rawUser == "" && rawPass == "" {
			return "", nil
		}
		encUser := percentEncodeWHATWG(rawUser, shouldPercentEncodeWHATWGUserInfoByte)
		encPass := percentEncodeWHATWG(rawPass, shouldPercentEncodeWHATWGUserInfoByte)
		if encPass == "" {
			return encUser + "@", url.User(string(whatwgPercentDecode(rawUser)))
		}
		return encUser + ":" + encPass + "@", url.UserPassword(string(whatwgPercentDecode(rawUser)), string(whatwgPercentDecode(rawPass)))
	}
	encUser := percentEncodeWHATWG(rawUserInfo, shouldPercentEncodeWHATWGUserInfoByte)
	return encUser + "@", url.User(string(whatwgPercentDecode(rawUserInfo)))
}

// resolveWHATWGPathSegments normalizes an HTTP(S) URL path per WHATWG URL Standard §4.3:
// converts literal '\' to '/' (without touching %5C), resolves single-dot (., %2e) and
// double-dot (.., .%2e, %2e., %2e%2e) segments on literal '/' boundaries without decoding
// %2F/%2f, and percent-encodes only the WHATWG path percent-encode set.
func resolveWHATWGPathSegments(rawPath string) string {
	if rawPath == "" {
		return "/"
	}
	slashed := strings.ReplaceAll(rawPath, `\`, "/")
	trimmed := strings.TrimPrefix(slashed, "/")
	segments := strings.Split(trimmed, "/")
	stack := make([]string, 0, len(segments))
	for i, seg := range segments {
		isLast := i == len(segments)-1
		lower := strings.ToLower(seg)
		switch lower {
		case ".", "%2e":
			if isLast {
				stack = append(stack, "")
			}
		case "..", ".%2e", "%2e.", "%2e%2e":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			if isLast {
				stack = append(stack, "")
			}
		default:
			stack = append(stack, encodeWHATWGPathSegment(seg))
		}
	}
	return "/" + strings.Join(stack, "/")
}

func setURLPathPreservingEscapes(u *url.URL, escapedPath string) {
	if unescaped, err := url.PathUnescape(escapedPath); err == nil {
		u.Path = unescaped
		u.RawPath = escapedPath
	} else {
		u.Path = escapedPath
		u.RawPath = ""
	}
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// whatwgPercentDecode decodes valid %XX byte sequences per WHATWG URL Standard §1.3,
// leaving non-hex '%' bytes intact (which are subsequently rejected as forbidden domain code points).
func whatwgPercentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, ok1 := hexVal(s[i+1]); ok1 {
				if lo, ok2 := hexVal(s[i+2]); ok2 {
					out = append(out, (hi<<4)|lo)
					i += 2
					continue
				}
			}
		}
		out = append(out, s[i])
	}
	return out
}

type parsedWHATWGURL struct {
	Scheme         string
	UserInfoPrefix string
	User           *url.Userinfo
	Host           string
	HostPort       string
	IsLocal        bool
	Path           string
	RawQuery       string
	HasQuery       bool
}

func (p parsedWHATWGURL) String() string {
	base := p.Scheme + "://" + p.UserInfoPrefix + p.HostPort + p.Path
	if p.RawQuery != "" {
		return base + "?" + p.RawQuery
	}
	return base
}

// RedactedString returns the canonical URL without authority userinfo credentials or query
// parameters so display-only URLs never leak Basic-auth userinfo or query secrets.
func (p parsedWHATWGURL) RedactedString() string {
	return p.Scheme + "://" + p.HostPort + p.Path
}

// sourceID returns an opaque, credential- and query-sensitive SHA-256 identifier over the
// actual Basic-auth credentials sent on the wire together with the canonical WHATWG request
// target (scheme, host/port, path, and query, with fragment stripped). Equivalent percent-
// encoded spellings of the same Basic-auth credentials (e.g. demo vs %64emo) hash identically.
func (p parsedWHATWGURL) sourceID() string {
	authKey := "none"
	if p.User != nil {
		pass, _ := p.User.Password()
		authKey = "basic:" + base64.StdEncoding.EncodeToString([]byte(p.User.Username()+":"+pass))
	}
	target := p.Scheme + "://" + p.HostPort + p.Path
	if p.RawQuery != "" {
		target += "?" + p.RawQuery
	}
	sum := sha256.Sum256([]byte(authKey + "\x00" + target))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// parseWHATWGHTTPURL parses raw as an http(s) URL per WHATWG URL Standard §4.3 without relying on
// net/url.Parse (which rejects literal lone '%' and re-encodes '|' and '^').
// Invalid URLs, invalid ports (outside 1..65535), invalid numeric hosts, forbidden domain code
// points, or unresolved $VAR/${VAR} placeholders anywhere in the URL return (zero, false).
func parseWHATWGHTTPURL(raw string) (parsedWHATWGURL, bool) {
	if unresolvedEnvVarPattern.MatchString(raw) {
		return parsedWHATWGURL{}, false
	}
	s := stripWHATWGTabsAndNewlines(trimWHATWGC0AndSpace(raw))
	if s == "" || unresolvedEnvVarPattern.MatchString(s) {
		return parsedWHATWGURL{}, false
	}

	schemeEnd := strings.Index(s, "://")
	if schemeEnd <= 0 {
		return parsedWHATWGURL{}, false
	}
	scheme := strings.ToLower(s[:schemeEnd])
	if scheme != "http" && scheme != "https" {
		return parsedWHATWGURL{}, false
	}
	rest := s[schemeEnd+3:]
	authEnd := strings.IndexAny(rest, `/\?#`)
	authority := rest
	tail := ""
	if authEnd >= 0 {
		authority = rest[:authEnd]
		tail = rest[authEnd:]
	}
	var (
		userInfoPrefix string
		userInfo       *url.Userinfo
	)
	hostPort := authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		userInfoPrefix, userInfo = encodeWHATWGUserInfo(authority[:at])
		hostPort = authority[at+1:]
	}
	if hostPort == "" {
		return parsedWHATWGURL{}, false
	}

	// Strip fragment, split query, and normalize path + query per WHATWG §4.3.
	if fragIdx := strings.IndexByte(tail, '#'); fragIdx >= 0 {
		tail = tail[:fragIdx]
	}
	rawPath := tail
	rawQuery := ""
	hasQuery := false
	if qIdx := strings.IndexByte(tail, '?'); qIdx >= 0 {
		rawPath = tail[:qIdx]
		rawQuery = tail[qIdx+1:]
		hasQuery = true
	}
	normPath := resolveWHATWGPathSegments(rawPath)
	normQuery := ""
	if rawQuery != "" {
		normQuery = encodeWHATWGSpecialQuery(rawQuery)
	}

	var (
		canonHost string
		portStr   string
		local     bool
	)

	if strings.HasPrefix(hostPort, "[") {
		// IPv6 host literal (preserving RFC 6874 %25<zone> when present).
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx < 0 {
			return parsedWHATWGURL{}, false
		}
		rawHost := hostPort[1:closeIdx]
		afterBracket := hostPort[closeIdx+1:]
		if afterBracket != "" {
			if !strings.HasPrefix(afterBracket, ":") {
				return parsedWHATWGURL{}, false
			}
			portStr = afterBracket[1:]
		}
		canonPort, ok := canonicalizeEndpointPort(scheme, portStr)
		if !ok {
			return parsedWHATWGURL{}, false
		}
		if rawHost == "" {
			return parsedWHATWGURL{}, false
		}
		ipStr := rawHost
		zoneSuffix := ""
		if idx := strings.IndexByte(rawHost, '%'); idx >= 0 {
			ipStr = rawHost[:idx]
			zoneSuffix = rawHost[idx:]
			if !strings.HasPrefix(zoneSuffix, "%25") || len(zoneSuffix) <= 3 {
				return parsedWHATWGURL{}, false
			}
			for i := 3; i < len(zoneSuffix); i++ {
				c := zoneSuffix[i]
				if c <= 0x20 || c >= 0x7F || c == '%' || c == '/' || c == '\\' {
					return parsedWHATWGURL{}, false
				}
			}
		}
		addr, perr := netip.ParseAddr(ipStr)
		if perr != nil || !addr.Is6() {
			return parsedWHATWGURL{}, false
		}
		canonHost = addr.String() + zoneSuffix
		return parsedWHATWGURL{
			Scheme:         scheme,
			UserInfoPrefix: userInfoPrefix,
			User:           userInfo,
			Host:           canonHost,
			HostPort:       formatEndpointHostPort(canonHost, canonPort),
			IsLocal:        isLocalIPAddr(addr),
			Path:           normPath,
			RawQuery:       normQuery,
			HasQuery:       hasQuery,
		}, true
	}

	// Non-IPv6 host[:port].
	rawHostPart := hostPort
	if colon := strings.LastIndexByte(hostPort, ':'); colon >= 0 {
		rawHostPart = hostPort[:colon]
		portStr = hostPort[colon+1:]
	}
	if rawHostPart == "" {
		return parsedWHATWGURL{}, false
	}
	canonPort, ok := canonicalizeEndpointPort(scheme, portStr)
	if !ok {
		return parsedWHATWGURL{}, false
	}
	portStr = canonPort

	decodedBytes := whatwgPercentDecode(rawHostPart)
	if !utf8.Valid(decodedBytes) {
		return parsedWHATWGURL{}, false
	}
	decodedHost := string(decodedBytes)
	if decodedHost == "" || hasWHATWGForbiddenHostCodePoint(decodedHost) {
		return parsedWHATWGURL{}, false
	}

	asciiHost, ierr := whatwgIDNAProfile.ToASCII(decodedHost)
	if ierr != nil {
		return parsedWHATWGURL{}, false
	}
	asciiHost = strings.ToLower(asciiHost)
	if asciiHost == "" || hasWHATWGForbiddenDomainCodePoint(asciiHost) {
		return parsedWHATWGURL{}, false
	}

	if addr, perr := netip.ParseAddr(asciiHost); perr == nil {
		canonHost = addr.String()
		local = isLocalIPAddr(addr)
	} else if addr, ok, invalidNum := parseWHATWGIPv4(asciiHost); ok {
		canonHost = addr.String()
		local = isLocalIPAddr(addr)
	} else if invalidNum {
		return parsedWHATWGURL{}, false
	} else {
		hostNoDot := strings.TrimSuffix(asciiHost, ".")
		if hostNoDot == "" {
			return parsedWHATWGURL{}, false
		}
		canonHost = asciiHost
		local = hostNoDot == "localhost" || strings.HasSuffix(hostNoDot, ".localhost") || strings.HasSuffix(hostNoDot, ".local")
	}

	return parsedWHATWGURL{
		Scheme:         scheme,
		UserInfoPrefix: userInfoPrefix,
		User:           userInfo,
		Host:           canonHost,
		HostPort:       formatEndpointHostPort(canonHost, portStr),
		IsLocal:        local,
		Path:           normPath,
		RawQuery:       normQuery,
		HasQuery:       hasQuery,
	}, true
}

// normalizeEndpointURL parses raw as an http(s) endpoint URL using WHATWG URL Standard §4.3
// preprocessing, host percent-decoding, and non-transitional UTS #46 domain-to-ASCII normalization
// BEFORE numeric IPv4 parsing.
func normalizeEndpointURL(raw string) (normalized *url.URL, valid bool, isLocal bool) {
	p, ok := parseWHATWGHTTPURL(raw)
	if !ok {
		return nil, false, false
	}
	u := &url.URL{
		Scheme:   p.Scheme,
		User:     p.User,
		Host:     p.HostPort,
		RawQuery: p.RawQuery,
	}
	setURLPathPreservingEscapes(u, p.Path)
	return u, true, p.IsLocal
}

// classifyEndpointURL validates raw as an http(s) endpoint URL and classifies whether it targets
// a local/private network address. Invalid URLs, invalid ports, invalid numeric hosts, or
// unresolved $VAR/${VAR} placeholders anywhere in the URL return (false, false) so callers treat
// locality as unknown rather than explicitRemote.
func classifyEndpointURL(raw string) (valid bool, isLocal bool) {
	p, ok := parseWHATWGHTTPURL(raw)
	return ok, p.IsLocal
}

func isLocalBaseURL(raw string) bool {
	valid, local := classifyEndpointURL(raw)
	return valid && local
}

func deriveMetricsURL(baseURL string) string {
	if p, ok := parseWHATWGHTTPURL(baseURL); ok {
		escaped := strings.TrimRight(p.Path, "/")
		escaped = strings.TrimSuffix(escaped, "/v1")
		p.Path = escaped + "/metrics"
		p.RawQuery = ""
		p.HasQuery = false
		return p.String()
	}
	trimmed := strings.TrimRight(baseURL, "/")
	trimmed = strings.TrimSuffix(trimmed, "/v1")
	return trimmed + "/metrics"
}

// CanonicalMetricsURL normalizes a Prometheus /metrics URL for both HTTP scraping and exact
// endpoint matching across parent and child processes using WHATWG preprocessing, port, path,
// and query canonicalization. Significant trailing slashes and explicit HTTP query parameters
// are preserved verbatim while fragments and empty trailing '?' are stripped.
func CanonicalMetricsURL(raw string) string {
	s := TrimWHATWGURLSpace(raw)
	if s == "" {
		return ""
	}
	p, ok := parseWHATWGHTTPURL(raw)
	if !ok {
		return s
	}
	return p.String()
}

// RedactMetricsURL canonicalizes raw as an http(s) Prometheus /metrics URL and strips any
// authority userinfo and query parameters so credentials/tokens are never persisted in display URLs.
func RedactMetricsURL(raw string) string {
	s := TrimWHATWGURLSpace(raw)
	if s == "" {
		return ""
	}
	p, ok := parseWHATWGHTTPURL(raw)
	if !ok {
		return ""
	}
	return p.RedactedString()
}

// MetricsSourceID returns an opaque, credential- and query-sensitive SHA-256 identifier
// ("sha256:<64 hex>") for an http(s) Prometheus /metrics URL so parent/child coordination and
// cluster deduplication compare exact source identities (including Basic-auth credentials and
// query parameters) without persisting raw URLs, credentials, or query strings to disk or env.
func MetricsSourceID(raw string) string {
	if TrimWHATWGURLSpace(raw) == "" {
		return ""
	}
	p, ok := parseWHATWGHTTPURL(raw)
	if !ok {
		return ""
	}
	return p.sourceID()
}

// NormalizeMetricsSourceID validates and lowercases an opaque "sha256:<64 hex>" source identifier.
// Returns "" for any value that is not a valid SHA-256 source ID.
func NormalizeMetricsSourceID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	const prefix = "sha256:"
	if !strings.HasPrefix(s, prefix) {
		return ""
	}
	h := s[len(prefix):]
	if len(h) != 64 {
		return ""
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

// MetricsSnapshot holds cumulative token counters scraped from a local inference engine's
// Prometheus /metrics endpoint (vLLM, SGLang, or llama.cpp / Strata).
type MetricsSnapshot struct {
	PromptTokens      float64
	GenTokens         float64
	PromptSeries      map[string]float64
	GenSeries         map[string]float64
	PromptInvalid     bool
	GenInvalid        bool
	HasPrompt         bool
	HasGen            bool
	Engine            string // "vllm" | "sglang" | "llamacpp"
	EffectiveURL      string // display-only post-redirect target URL (userinfo & query stripped)
	EffectiveSourceID string // opaque SHA-256 identity of final post-redirect target (incl. userinfo & query)
	OK                bool
}

type vllmSnapshot struct {
	promptTokens      float64
	genTokens         float64
	promptSeries      map[string]float64
	genSeries         map[string]float64
	promptInvalid     bool
	genInvalid        bool
	hasPrompt         bool
	hasGen            bool
	effectiveURL      string
	effectiveSourceID string
	ok                bool
}

type connClosingReadCloser struct {
	io.ReadCloser
	conn net.Conn
}

func (c *connClosingReadCloser) Close() error {
	err1 := c.ReadCloser.Close()
	err2 := c.conn.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

func isWHATWGSlash(c byte) bool {
	return c == '/' || c == '\\'
}

// splitWHATWGScheme extracts an ASCII URL scheme prefix ("scheme:") if loc starts with a valid
// WHATWG scheme ([A-Za-z][A-Za-z0-9+.-]*:).
func splitWHATWGScheme(loc string) (scheme string, rest string, hasScheme bool) {
	if len(loc) == 0 {
		return "", "", false
	}
	c0 := loc[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z')) {
		return "", "", false
	}
	for i := 1; i < len(loc); i++ {
		c := loc[i]
		if c == ':' {
			return strings.ToLower(loc[:i]), loc[i+1:], true
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return "", "", false
		}
	}
	return "", "", false
}

// resolveWHATWGRedirectURL resolves an HTTP redirect Location header against base using
// WHATWG URL Standard §4.3 rules (matching Node v22 new URL(location, base)).
// Only http and https targets are accepted.
func resolveWHATWGRedirectURL(base parsedWHATWGURL, location string) (parsedWHATWGURL, bool) {
	loc := stripWHATWGTabsAndNewlines(TrimWHATWGURLSpace(location))
	if loc == "" {
		return base, true
	}

	if scheme, rest, hasScheme := splitWHATWGScheme(loc); hasScheme {
		if scheme != "http" && scheme != "https" {
			return parsedWHATWGURL{}, false
		}
		if len(rest) >= 2 && isWHATWGSlash(rest[0]) && isWHATWGSlash(rest[1]) {
			return parseWHATWGHTTPURL(scheme + "://" + strings.TrimLeft(rest, `/\`))
		}
		if scheme != base.Scheme {
			return parseWHATWGHTTPURL(scheme + "://" + strings.TrimLeft(rest, `/\`))
		}
		// Same special scheme without leading double slash (e.g. "http:counters" against http base):
		// WHATWG treats the remainder as relative to base.
		loc = rest
		if loc == "" {
			return base, true
		}
	}

	// Protocol-relative (//host/path, /\host/path, \/host/path, \\host/path).
	if len(loc) >= 2 && isWHATWGSlash(loc[0]) && isWHATWGSlash(loc[1]) {
		return parseWHATWGHTTPURL(base.Scheme + "://" + strings.TrimLeft(loc, `/\`))
	}

	// Fragment-only: preserves base path and query verbatim.
	if strings.HasPrefix(loc, "#") {
		return base, true
	}

	// Query-relative: preserves base path and authority verbatim, replaces query.
	if strings.HasPrefix(loc, "?") {
		rawQ := loc[1:]
		if fragIdx := strings.IndexByte(rawQ, '#'); fragIdx >= 0 {
			rawQ = rawQ[:fragIdx]
		}
		if unresolvedEnvVarPattern.MatchString(rawQ) {
			return parsedWHATWGURL{}, false
		}
		out := base
		out.HasQuery = true
		if rawQ != "" {
			out.RawQuery = encodeWHATWGSpecialQuery(rawQ)
		} else {
			out.RawQuery = ""
		}
		return out, true
	}

	// Root-relative (/abs/path or \abs\path).
	if isWHATWGSlash(loc[0]) {
		resolved, ok := parseWHATWGHTTPURL(base.Scheme + "://" + base.HostPort + loc)
		if !ok {
			return parsedWHATWGURL{}, false
		}
		resolved.UserInfoPrefix = base.UserInfoPrefix
		resolved.User = base.User
		return resolved, true
	}

	// Path-relative (e.g. "counters", "./counters", "../other/metrics?x=1").
	dirPrefix := "/"
	if lastSlash := strings.LastIndexByte(base.Path, '/'); lastSlash >= 0 {
		dirPrefix = base.Path[:lastSlash+1]
	}
	resolved, ok := parseWHATWGHTTPURL(base.Scheme + "://" + base.HostPort + dirPrefix + loc)
	if !ok {
		return parsedWHATWGURL{}, false
	}
	resolved.UserInfoPrefix = base.UserInfoPrefix
	resolved.User = base.User
	return resolved, true
}

func doRawWHATWGGet(ctx context.Context, transport *http.Transport, cur parsedWHATWGURL) (*http.Response, error) {
	if !strings.HasPrefix(cur.Path, "//") {
		reqURL := &url.URL{
			Scheme:   cur.Scheme,
			Host:     cur.HostPort,
			Opaque:   cur.Path,
			RawQuery: cur.RawQuery,
		}
		req := (&http.Request{
			Method:     http.MethodGet,
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     make(http.Header),
			Host:       cur.HostPort,
			URL:        reqURL,
		}).WithContext(ctx)
		req.Header.Set("User-Agent", "realism-bench")
		if cur.User != nil {
			pass, _ := cur.User.Password()
			req.SetBasicAuth(cur.User.Username(), pass)
		}
		return transport.RoundTrip(req)
	}

	// Go's url.URL.RequestURI() corrupts Opaque paths starting with "//" into "scheme://...",
	// so send the raw HTTP/1.1 request line directly over TCP/TLS to preserve the exact wire bytes.
	dialAddr := cur.HostPort
	if _, _, err := net.SplitHostPort(dialAddr); err != nil {
		defaultPort := "80"
		if cur.Scheme == "https" {
			defaultPort = "443"
		}
		dialHost := cur.Host
		if strings.Contains(dialHost, "%25") {
			dialHost = strings.Replace(dialHost, "%25", "%", 1)
		}
		dialAddr = net.JoinHostPort(dialHost, defaultPort)
	} else if strings.Contains(dialAddr, "%25") {
		dialAddr = strings.Replace(dialAddr, "%25", "%", 1)
	}

	var (
		conn net.Conn
		err  error
	)
	if cur.Scheme == "https" {
		tlsDialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: 2 * time.Second},
			Config:    &tls.Config{ServerName: cur.Host},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", dialAddr)
	} else {
		dialer := &net.Dialer{Timeout: 2 * time.Second}
		conn, err = dialer.DialContext(ctx, "tcp", dialAddr)
	}
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	}

	requestTarget := cur.Path
	if cur.RawQuery != "" {
		requestTarget += "?" + cur.RawQuery
	}
	authHeader := ""
	if cur.User != nil {
		pass, _ := cur.User.Password()
		encoded := base64.StdEncoding.EncodeToString([]byte(cur.User.Username() + ":" + pass))
		authHeader = "Authorization: Basic " + encoded + "\r\n"
	}
	rawReq := "GET " + requestTarget + " HTTP/1.1\r\n" +
		"Host: " + cur.HostPort + "\r\n" +
		"User-Agent: realism-bench\r\n" +
		authHeader +
		"Connection: close\r\n" +
		"\r\n"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		_ = conn.Close()
		return nil, err
	}

	const maxInterimResponses = 5
	br := bufio.NewReader(conn)
	dummyReq := &http.Request{Method: http.MethodGet}
	var resp *http.Response
	for interim := 0; ; interim++ {
		resp, err = http.ReadResponse(br, dummyReq)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		if resp.StatusCode >= 100 && resp.StatusCode <= 199 && resp.StatusCode != http.StatusSwitchingProtocols {
			_ = resp.Body.Close()
			if interim >= maxInterimResponses {
				_ = conn.Close()
				return nil, fmt.Errorf("too many 1xx interim responses")
			}
			continue
		}
		break
	}
	resp.Body = &connClosingReadCloser{ReadCloser: resp.Body, conn: conn}
	return resp, nil
}

// ScrapeInferenceMetrics scrapes Prometheus /metrics counters from vLLM, SGLang, or llama.cpp/Strata.
// It uses our WHATWG URL parser, a 10-hop WHATWG redirect resolver at the transport layer (bypassing
// net/url redirect pre-parsing), authority-scoped Basic Auth, RFC 9110 1xx interim handling, and raw
// wire request-target preservation (including paths starting with "//") so literal '|', '^', preserved
// %2F escapes, significant trailing slashes, literal lone '%', and percent-encoded non-ASCII bytes
// reach the server verbatim matching Node v22.
func ScrapeInferenceMetrics(metricsURL string) MetricsSnapshot {
	if TrimWHATWGURLSpace(metricsURL) == "" {
		return MetricsSnapshot{}
	}
	parsed, ok := parseWHATWGHTTPURL(metricsURL)
	if !ok {
		return MetricsSnapshot{}
	}
	const maxRedirects = 10
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
		}
	}
	transport.DisableKeepAlives = true
	transport.ForceAttemptHTTP2 = true
	transport.DialContext = (&net.Dialer{Timeout: 2 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 2 * time.Second
	defer transport.CloseIdleConnections()

	cur := parsed
	for hop := 0; hop <= maxRedirects; hop++ {
		resp, err := doRawWHATWGGet(ctx, transport, cur)
		if err != nil {
			return MetricsSnapshot{}
		}
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			loc := resp.Header.Get("Location")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			if hop == maxRedirects || TrimWHATWGURLSpace(loc) == "" {
				return MetricsSnapshot{}
			}
			next, ok := resolveWHATWGRedirectURL(cur, loc)
			if !ok {
				return MetricsSnapshot{}
			}
			if next.User == nil && cur.User != nil && next.Scheme == cur.Scheme && next.HostPort == cur.HostPort {
				next.User = cur.User
				next.UserInfoPrefix = cur.UserInfoPrefix
			}
			cur = next
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			return MetricsSnapshot{}
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetricsBodyBytes+1))
		_ = resp.Body.Close()
		if err != nil || int64(len(body)) > maxMetricsBodyBytes {
			return MetricsSnapshot{}
		}
		snap := parsePrometheusTokenMetrics(string(body))
		if snap.OK {
			snap.EffectiveURL = cur.RedactedString()
			snap.EffectiveSourceID = cur.sourceID()
		}
		return snap
	}
	return MetricsSnapshot{}
}

type promCounterKind int

const (
	promCounterNone promCounterKind = iota
	promCounterPrompt
	promCounterGen
)

func classifyPromCounter(metricName string) (promCounterKind, string) {
	switch metricName {
	case "vllm:prompt_tokens_total":
		return promCounterPrompt, "vllm"
	case "vllm:generation_tokens_total":
		return promCounterGen, "vllm"
	case "sglang:prompt_tokens_total":
		return promCounterPrompt, "sglang"
	case "sglang:generation_tokens_total":
		return promCounterGen, "sglang"
	case "llamacpp:prompt_tokens_total":
		return promCounterPrompt, "llamacpp"
	case "llamacpp:tokens_predicted_total":
		return promCounterGen, "llamacpp"
	default:
		return promCounterNone, ""
	}
}

func isPromMetricStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == ':'
}

func isPromMetricChar(c byte) bool {
	return isPromMetricStart(c) || (c >= '0' && c <= '9')
}

func isPromLabelStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isPromLabelChar(c byte) bool {
	return isPromLabelStart(c) || (c >= '0' && c <= '9')
}

func isPromWS(c byte) bool {
	return c == ' ' || c == '\t'
}

func formatCanonicalPromSeriesKey(metricName string, labels map[string]string) string {
	if len(labels) == 0 {
		return metricName
	}
	keys := make([]string, 0, len(labels))
	for k, v := range labels {
		// Per Prometheus exposition format, an empty label value is equivalent to omitting the label.
		if v == "" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return metricName
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(metricName)
	b.WriteByte('{')
	for idx, k := range keys {
		if idx > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		v := labels[k]
		for i := 0; i < len(v); i++ {
			switch v[i] {
			case '\\':
				b.WriteString(`\\`)
			case '"':
				b.WriteString(`\"`)
			case '\n':
				b.WriteString(`\n`)
			default:
				b.WriteByte(v[i])
			}
		}
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

type parsedPromSample struct {
	metricName string
	seriesKey  string
	val        float64
	valid      bool
	ignored    bool
}

// parsePrometheusSampleLine parses a single Prometheus text exposition sample line strictly
// left-to-right: metric_name [ "{" labels "}" ] <ws> value [ <ws> timestamp ].
// Unrecognized metric names, blank lines, and comment lines return ignored=true.
// Recognized prompt/generation metric lines that are malformed or have NaN/Inf values return
// ignored=false, valid=false so callers invalidate that counter family.
func parsePrometheusSampleLine(line string) parsedPromSample {
	s := strings.TrimRight(line, "\r")
	start := 0
	for start < len(s) && isPromWS(s[start]) {
		start++
	}
	end := len(s)
	for end > start && isPromWS(s[end-1]) {
		end--
	}
	s = s[start:end]
	if s == "" || s[0] == '#' {
		return parsedPromSample{ignored: true}
	}
	if !isPromMetricStart(s[0]) {
		return parsedPromSample{ignored: true}
	}
	i := 1
	for i < len(s) && isPromMetricChar(s[i]) {
		i++
	}
	metricName := s[:i]
	if kind, _ := classifyPromCounter(metricName); kind == promCounterNone {
		return parsedPromSample{ignored: true}
	}

	wsBeforeBrace := false
	for i < len(s) && isPromWS(s[i]) {
		wsBeforeBrace = true
		i++
	}

	var labels map[string]string
	if i < len(s) && s[i] == '{' {
		i++ // consume '{'
		labels = make(map[string]string)
		closed := false
		for {
			for i < len(s) && isPromWS(s[i]) {
				i++
			}
			if i >= len(s) {
				break
			}
			if s[i] == '}' {
				i++
				closed = true
				break
			}
			if !isPromLabelStart(s[i]) {
				return parsedPromSample{metricName: metricName}
			}
			nameStart := i
			i++
			for i < len(s) && isPromLabelChar(s[i]) {
				i++
			}
			labelName := s[nameStart:i]
			for i < len(s) && isPromWS(s[i]) {
				i++
			}
			if i >= len(s) || s[i] != '=' {
				return parsedPromSample{metricName: metricName}
			}
			i++ // consume '='
			for i < len(s) && isPromWS(s[i]) {
				i++
			}
			if i >= len(s) || s[i] != '"' {
				return parsedPromSample{metricName: metricName}
			}
			i++ // consume opening '"'
			var valBuf strings.Builder
			quoteClosed := false
			for i < len(s) {
				c := s[i]
				if c == '"' {
					i++
					quoteClosed = true
					break
				}
				if c == '\\' {
					i++
					if i >= len(s) {
						return parsedPromSample{metricName: metricName}
					}
					switch s[i] {
					case 'n':
						valBuf.WriteByte('\n')
					case '\\':
						valBuf.WriteByte('\\')
					case '"':
						valBuf.WriteByte('"')
					default:
						return parsedPromSample{metricName: metricName}
					}
					i++
					continue
				}
				if c == '\n' {
					return parsedPromSample{metricName: metricName}
				}
				valBuf.WriteByte(c)
				i++
			}
			if !quoteClosed {
				return parsedPromSample{metricName: metricName}
			}
			if _, dup := labels[labelName]; dup {
				return parsedPromSample{metricName: metricName}
			}
			labels[labelName] = valBuf.String()
			for i < len(s) && isPromWS(s[i]) {
				i++
			}
			if i >= len(s) {
				return parsedPromSample{metricName: metricName}
			}
			if s[i] == ',' {
				i++
				continue
			}
			if s[i] == '}' {
				i++
				closed = true
				break
			}
			return parsedPromSample{metricName: metricName}
		}
		if !closed {
			return parsedPromSample{metricName: metricName}
		}
		// Require at least one space/tab after '}'.
		wsAfterBrace := false
		for i < len(s) && isPromWS(s[i]) {
			wsAfterBrace = true
			i++
		}
		if !wsAfterBrace {
			return parsedPromSample{metricName: metricName}
		}
	} else if !wsBeforeBrace {
		return parsedPromSample{metricName: metricName}
	}

	if i >= len(s) {
		return parsedPromSample{metricName: metricName}
	}
	valStart := i
	for i < len(s) && !isPromWS(s[i]) {
		i++
	}
	valStr := s[valStart:i]
	if valStr == "" || strings.ContainsRune(valStr, '_') {
		return parsedPromSample{metricName: metricName}
	}

	for i < len(s) && isPromWS(s[i]) {
		i++
	}
	if i < len(s) {
		tsStart := i
		for i < len(s) && !isPromWS(s[i]) {
			i++
		}
		tsStr := s[tsStart:i]
		for i < len(s) && isPromWS(s[i]) {
			i++
		}
		if i < len(s) {
			// Extra trailing tokens after timestamp.
			return parsedPromSample{metricName: metricName}
		}
		if !isValidPromTimestamp(tsStr) {
			return parsedPromSample{metricName: metricName}
		}
	}

	val, err := strconv.ParseFloat(valStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return parsedPromSample{metricName: metricName}
	}
	return parsedPromSample{
		metricName: metricName,
		seriesKey:  formatCanonicalPromSeriesKey(metricName, labels),
		val:        val,
		valid:      true,
	}
}

func isValidPromTimestamp(s string) bool {
	if s == "" {
		return false
	}
	start := 0
	if s[0] == '-' {
		start = 1
		if len(s) == 1 {
			return false
		}
	}
	for i := start; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func parsePrometheusTokenMetrics(body string) MetricsSnapshot {
	var snap MetricsSnapshot
	for _, line := range strings.Split(body, "\n") {
		sample := parsePrometheusSampleLine(line)
		if sample.ignored {
			continue
		}
		kind, engine := classifyPromCounter(sample.metricName)
		if kind == promCounterNone {
			continue
		}
		snap.Engine = engine
		snap.OK = true
		switch kind {
		case promCounterPrompt:
			if !sample.valid {
				snap.PromptInvalid = true
				continue
			}
			if snap.PromptSeries == nil {
				snap.PromptSeries = make(map[string]float64)
			}
			if _, dup := snap.PromptSeries[sample.seriesKey]; dup {
				snap.PromptInvalid = true
				continue
			}
			snap.PromptSeries[sample.seriesKey] = sample.val
		case promCounterGen:
			if !sample.valid {
				snap.GenInvalid = true
				continue
			}
			if snap.GenSeries == nil {
				snap.GenSeries = make(map[string]float64)
			}
			if _, dup := snap.GenSeries[sample.seriesKey]; dup {
				snap.GenInvalid = true
				continue
			}
			snap.GenSeries[sample.seriesKey] = sample.val
		}
	}
	if snap.PromptInvalid {
		snap.PromptSeries = nil
		snap.PromptTokens = 0
		snap.HasPrompt = false
	} else if len(snap.PromptSeries) > 0 {
		var sum float64
		for _, v := range snap.PromptSeries {
			sum += v
		}
		snap.PromptTokens = sum
		snap.HasPrompt = true
	}
	if snap.GenInvalid {
		snap.GenSeries = nil
		snap.GenTokens = 0
		snap.HasGen = false
	} else if len(snap.GenSeries) > 0 {
		var sum float64
		for _, v := range snap.GenSeries {
			sum += v
		}
		snap.GenTokens = sum
		snap.HasGen = true
	}
	return snap
}

// hashSeriesKey returns an opaque SHA-256 identifier ("sha256:<64 hex>") for a canonical
// Prometheus series key so label values (which may contain endpoints, URLs, or secrets) are
// never persisted verbatim in local suite telemetry sidecars while preserving exact key matching.
func hashSeriesKey(canonicalKey string) string {
	sum := sha256.Sum256([]byte(canonicalKey))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func hashSeriesMap(src map[string]float64) map[string]float64 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]float64, len(src))
	for k, v := range src {
		dst[hashSeriesKey(k)] = v
	}
	return dst
}

func effectiveSeriesMap(series map[string]float64, has, invalid bool, scalar float64) map[string]float64 {
	if invalid || !has {
		return nil
	}
	if len(series) > 0 {
		return series
	}
	if math.IsNaN(scalar) || math.IsInf(scalar, 0) {
		return nil
	}
	return map[string]float64{"": scalar}
}

// ComputeSeriesFamilyDelta computes the summed delta across matched canonical Prometheus time
// series for a single counter family (prompt or generation). It returns (0, false) if either
// snapshot invalidated the family, if either series map is empty, if the exact set of series
// keys differs between before and after (e.g. a newly visible labeled series without a baseline
// or a vanished series), or if any matched series decreased.
func ComputeSeriesFamilyDelta(before, after map[string]float64, beforeInvalid, afterInvalid bool) (int64, bool) {
	if beforeInvalid || afterInvalid || len(before) == 0 || len(after) == 0 || len(before) != len(after) {
		return 0, false
	}
	var sum float64
	for k, bVal := range before {
		aVal, ok := after[k]
		if !ok {
			return 0, false
		}
		if math.IsNaN(bVal) || math.IsInf(bVal, 0) || math.IsNaN(aVal) || math.IsInf(aVal, 0) {
			return 0, false
		}
		if aVal < bVal {
			return 0, false
		}
		sum += aVal - bVal
	}
	if math.IsNaN(sum) || math.IsInf(sum, 0) {
		return 0, false
	}
	delta := int64(math.Round(sum))
	if delta < 0 {
		return 0, false
	}
	return delta, true
}

func compatibleEffectiveSources(beforeID, afterID, beforeURL, afterURL string) bool {
	if beforeID != "" || afterID != "" {
		b := NormalizeMetricsSourceID(beforeID)
		a := NormalizeMetricsSourceID(afterID)
		return b != "" && a != "" && b == a
	}
	if beforeURL == "" && afterURL == "" {
		return true
	}
	return beforeURL != "" && afterURL != "" && beforeURL == afterURL
}

// ComputeSnapshotFamilyDelta evaluates the series-matched delta for prompt (isGen=false) or
// generation (isGen=true) across two MetricsSnapshot scrapes from compatible effective targets.
func ComputeSnapshotFamilyDelta(before, after MetricsSnapshot, isGen bool) (int64, bool) {
	if !before.OK || !after.OK || !compatibleEffectiveSources(before.EffectiveSourceID, after.EffectiveSourceID, before.EffectiveURL, after.EffectiveURL) {
		return 0, false
	}
	if isGen {
		bMap := effectiveSeriesMap(before.GenSeries, before.HasGen, before.GenInvalid, before.GenTokens)
		aMap := effectiveSeriesMap(after.GenSeries, after.HasGen, after.GenInvalid, after.GenTokens)
		return ComputeSeriesFamilyDelta(bMap, aMap, before.GenInvalid, after.GenInvalid)
	}
	bMap := effectiveSeriesMap(before.PromptSeries, before.HasPrompt, before.PromptInvalid, before.PromptTokens)
	aMap := effectiveSeriesMap(after.PromptSeries, after.HasPrompt, after.PromptInvalid, after.PromptTokens)
	return ComputeSeriesFamilyDelta(bMap, aMap, before.PromptInvalid, after.PromptInvalid)
}

func scrapeVLLMMetrics(metricsURL string) vllmSnapshot {
	s := ScrapeInferenceMetrics(metricsURL)
	return vllmSnapshot{
		promptTokens:      s.PromptTokens,
		genTokens:         s.GenTokens,
		promptSeries:      s.PromptSeries,
		genSeries:         s.GenSeries,
		promptInvalid:     s.PromptInvalid,
		genInvalid:        s.GenInvalid,
		hasPrompt:         s.HasPrompt,
		hasGen:            s.HasGen,
		effectiveURL:      s.EffectiveURL,
		effectiveSourceID: s.EffectiveSourceID,
		ok:                s.OK,
	}
}

// directUsageMeta records harness-direct token counts observed BEFORE any Prometheus /metrics
// fallback is applied, plus whether the /metrics fallback populated UsageInfo tokens.
type directUsageMeta struct {
	directInputTokens       int64
	directCachedInputTokens int64
	directOutputTokens      int64
	directTotalTokens       int64
	usedMetricsFallback     bool
}

// CollectUsage extracts token and cost telemetry after the harness finishes.
// Returns nil only if zero usage, cost, or local signal could be determined.
func CollectUsage(opts TelemetryOpts, startedAt, endedAt time.Time, isLocal bool, vllmBefore, vllmAfter vllmSnapshot, energy *runstore.EnergyInfo) *runstore.UsageInfo {
	u, _ := collectUsageWithDirectMeta(opts, startedAt, endedAt, isLocal, vllmBefore, vllmAfter, energy)
	return u
}

func collectUsageWithDirectMeta(opts TelemetryOpts, startedAt, endedAt time.Time, isLocal bool, vllmBefore, vllmAfter vllmSnapshot, energy *runstore.EnergyInfo) (*runstore.UsageInfo, directUsageMeta) {
	var u *runstore.UsageInfo
	switch strings.ToLower(strings.TrimSpace(opts.Harness)) {
	case "alex", "alex-harness":
		u = parseAlexSessionUsage(opts.WorkDir, startedAt, endedAt)
	case "omp":
		u = parseOmpSessionUsage(opts.Profile, opts.WorkDir, startedAt, endedAt)
	case "qwen", "qwen-code":
		u = parseQwenSessionUsageWithRuntimeDirs(opts.WorkDir, collectQwenCandidateRuntimeDirs(opts.QwenRuntimeDir, opts.QwenRuntimeDirs), startedAt, endedAt)
	case "claude":
		u = parseClaudeSessionUsage(opts.WorkDir, startedAt, endedAt)
	case "codex":
		u = parseCodexSessionUsage(opts.WorkDir, opts.Model, startedAt, endedAt)
	case "agy":
		u = parseAgySessionUsage(opts.WorkDir, opts.Model, startedAt, endedAt)
	}
	if u == nil {
		u = &runstore.UsageInfo{}
	}
	if isLocal {
		u.IsLocal = true
	}

	var directMeta directUsageMeta
	directMeta.directInputTokens = u.InputTokens
	directMeta.directCachedInputTokens = u.CachedInputTokens
	directMeta.directOutputTokens = u.OutputTokens
	directMeta.directTotalTokens = u.TotalTokens
	if directMeta.directTotalTokens == 0 && (u.InputTokens > 0 || u.CachedInputTokens > 0 || u.OutputTokens > 0) {
		directMeta.directTotalTokens = u.InputTokens + u.CachedInputTokens + u.OutputTokens
	}

	// Fallback / supplement local tokens from vLLM Prometheus /metrics delta.
	// Evaluate prompt and generation deltas independently with exact canonical series-identity
	// matching so omitted, invalidated (NaN/Inf), or newly visible labeled series never produce
	// bogus historical token deltas.
	if u.InputTokens == 0 && u.CachedInputTokens == 0 && u.OutputTokens == 0 && u.TotalTokens == 0 && vllmBefore.ok && vllmAfter.ok && compatibleEffectiveSources(vllmBefore.effectiveSourceID, vllmAfter.effectiveSourceID, vllmBefore.effectiveURL, vllmAfter.effectiveURL) {
		var dp, dg int64
		bPrompt := effectiveSeriesMap(vllmBefore.promptSeries, vllmBefore.hasPrompt, vllmBefore.promptInvalid, vllmBefore.promptTokens)
		aPrompt := effectiveSeriesMap(vllmAfter.promptSeries, vllmAfter.hasPrompt, vllmAfter.promptInvalid, vllmAfter.promptTokens)
		if d, ok := ComputeSeriesFamilyDelta(bPrompt, aPrompt, vllmBefore.promptInvalid, vllmAfter.promptInvalid); ok && d > 0 {
			dp = d
		}
		bGen := effectiveSeriesMap(vllmBefore.genSeries, vllmBefore.hasGen, vllmBefore.genInvalid, vllmBefore.genTokens)
		aGen := effectiveSeriesMap(vllmAfter.genSeries, vllmAfter.hasGen, vllmAfter.genInvalid, vllmAfter.genTokens)
		if d, ok := ComputeSeriesFamilyDelta(bGen, aGen, vllmBefore.genInvalid, vllmAfter.genInvalid); ok && d > 0 {
			dg = d
		}
		if dp > 0 || dg > 0 {
			if dp > 0 {
				u.InputTokens = dp
			}
			if dg > 0 {
				u.OutputTokens = dg
			}
			u.TotalTokens = u.InputTokens + u.OutputTokens
			directMeta.usedMetricsFallback = true
		}
	}
	if u.TotalTokens == 0 && (u.InputTokens > 0 || u.OutputTokens > 0 || u.CachedInputTokens > 0) {
		u.TotalTokens = u.InputTokens + u.CachedInputTokens + u.OutputTokens
	}

	if opts.ManualCostUSD > 0 {
		u.CostUSD = round5(opts.ManualCostUSD)
		u.CostSource = "manual"
	} else if u.CostUSD > 0 {
		u.CostUSD = round5(u.CostUSD)
		if u.CostSource == "" {
			u.CostSource = "harness"
		}
	} else if u.IsLocal {
		if energy != nil && energy.ElectricityUSD > 0 {
			u.CostUSD = round5(energy.ElectricityUSD)
			u.CostSource = "electricity"
		}
	} else if u.InputTokens > 0 || u.OutputTokens > 0 {
		if est, ok := EstimateCloudCostUSD(opts.Model, u.InputTokens, u.CachedInputTokens, u.OutputTokens); ok {
			u.CostUSD = round5(est)
			u.CostSource = "pricing_table"
		}
	}

	if !u.IsLocal && u.TotalTokens == 0 && u.CostUSD == 0 {
		return nil, directMeta
	}
	return u, directMeta
}

// collectAlexSessionDirs returns candidate alex session root directories in priority order
// ($ALEX_SESSIONS_DIR, $ALEX_HOME/sessions, ~/.alex/sessions, legacy ~/.alex-harness/sessions),
// deduplicating identical and symlink-aliased paths.
func collectAlexSessionDirs() []string {
	var raw []string
	if dir := strings.TrimSpace(os.Getenv("ALEX_SESSIONS_DIR")); dir != "" {
		raw = append(raw, dir)
	}
	if alexHome := strings.TrimSpace(os.Getenv("ALEX_HOME")); alexHome != "" {
		raw = append(raw, filepath.Join(alexHome, "sessions"))
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		raw = append(raw,
			filepath.Join(home, ".alex", "sessions"),
			filepath.Join(home, ".alex-harness", "sessions"),
		)
	}
	return collectAlexCandidateDirs(raw)
}

func collectAlexCandidateDirs(dirs []string) []string {
	var out []string
	seen := map[string]bool{}
	seenReal := map[string]bool{}
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		clean := filepath.Clean(d)
		if seen[clean] {
			continue
		}
		if realPath, err := filepath.EvalSymlinks(clean); err == nil && realPath != "" {
			realClean := filepath.Clean(realPath)
			if seenReal[realClean] {
				continue
			}
			seenReal[realClean] = true
		}
		seen[clean] = true
		out = append(out, clean)
	}
	return out
}

// findAlexSessionFiles locates top-level alex / alex-harness session JSONL files and nested
// subagent JSONL files across $ALEX_SESSIONS_DIR, $ALEX_HOME/sessions, ~/.alex/sessions, and
// legacy ~/.alex-harness/sessions in priority order during [startedAt, endedAt].
func findAlexSessionFiles(workDir string, startedAt, endedAt time.Time) (topFiles []string, subagentFiles []string) {
	dirs := collectAlexSessionDirs()
	for _, base := range dirs {
		top, sub := findSessionFilesInBaseExact(base, workDir, startedAt, endedAt)
		if len(top) > 0 || len(sub) > 0 {
			return top, sub
		}
	}
	for _, base := range dirs {
		top, sub := findSessionFilesInBaseFallback(base, workDir, startedAt, endedAt)
		if len(top) > 0 || len(sub) > 0 {
			return top, sub
		}
	}
	return nil, nil
}

// findOmpSessionFiles locates top-level omp session JSONL files and nested subagent JSONL files
// created/modified during [startedAt, endedAt] for workDir.
func findOmpSessionFiles(profile, workDir string, startedAt, endedAt time.Time) (topFiles []string, subagentFiles []string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil
	}
	base := filepath.Join(home, ".omp", "agent", "sessions")
	if strings.TrimSpace(profile) != "" {
		base = filepath.Join(home, ".omp", "profiles", profile, "agent", "sessions")
	}
	return findSessionFilesInBase(base, workDir, startedAt, endedAt)
}

type sessionSearchTarget struct {
	cleanWork  string
	workLeaf   string
	runSlug    string
	taskSlug   string
	encoded    string
	encodedDot string
	relEnc     string
	relEncDot  string
	rawSuffix  string
	normSuffix string
}

func isValidSessionPathSeg(s string) bool {
	return s != "" && s != "." && s != ".." && s != string(filepath.Separator)
}

func dotNormalizeSessionSeg(s string) string {
	return strings.ReplaceAll(s, ".", "-")
}

func buildSessionSearchTarget(workDir string) sessionSearchTarget {
	cleanWork := filepath.Clean(workDir)
	workLeaf := filepath.Base(cleanWork)
	if !isValidSessionPathSeg(workLeaf) {
		workLeaf = ""
	}
	runDir := filepath.Dir(cleanWork)
	runSlug := filepath.Base(runDir)
	if !isValidSessionPathSeg(runSlug) {
		runSlug = ""
	}
	taskParent := filepath.Dir(runDir)
	taskSlug := ""
	if taskParent != runDir {
		if cand := filepath.Base(taskParent); isValidSessionPathSeg(cand) {
			taskSlug = cand
		}
	}
	encoded := encodeSessionDir(cleanWork)
	var relEnc string
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		if rel, rerr := filepath.Rel(filepath.Clean(home), cleanWork); rerr == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, "..") {
			relEnc = strings.ReplaceAll(filepath.ToSlash(rel), "/", "-")
		}
	}
	var rawSuffix, normSuffix string
	if taskSlug != "" && runSlug != "" && workLeaf != "" {
		rawSuffix = taskSlug + "-" + runSlug + "-" + workLeaf
		normSuffix = dotNormalizeSessionSeg(taskSlug) + "-" + dotNormalizeSessionSeg(runSlug) + "-" + dotNormalizeSessionSeg(workLeaf)
	}
	return sessionSearchTarget{
		cleanWork:  cleanWork,
		workLeaf:   workLeaf,
		runSlug:    runSlug,
		taskSlug:   taskSlug,
		encoded:    encoded,
		encodedDot: dotNormalizeSessionSeg(encoded),
		relEnc:     relEnc,
		relEncDot:  dotNormalizeSessionSeg(relEnc),
		rawSuffix:  rawSuffix,
		normSuffix: normSuffix,
	}
}

func listSessionSubdirs(base string) []string {
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() {
			if st, serr := os.Stat(filepath.Join(base, name)); serr != nil || !st.IsDir() {
				continue
			}
		}
		dirs = append(dirs, name)
	}
	sort.Strings(dirs)
	return dirs
}

func matchesExactSessionPathDir(dirName string, target sessionSearchTarget) bool {
	for _, cand := range []string{target.encoded, target.encodedDot, target.relEnc, target.relEncDot} {
		if cand != "" && (dirName == cand || dirName == "-"+cand) {
			return true
		}
	}
	return false
}

func matchesExactTaskRunSuffixDir(dirName string, target sessionSearchTarget) bool {
	for _, suf := range []string{target.rawSuffix, target.normSuffix} {
		if suf != "" && (dirName == suf || strings.HasSuffix(dirName, "-"+suf)) {
			return true
		}
	}
	return false
}

func hasBoundedSessionToken(haystack, token string) bool {
	if haystack == "" || token == "" {
		return false
	}
	isDelim := func(b byte) bool {
		return b == '-' || b == '_' || b == '/'
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || isDelim(haystack[start-1])
		rightOK := end == len(haystack) || isDelim(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func knownBenchmarkTaskIDs() []string {
	seen := map[string]bool{}
	var ids []string
	for _, suite := range []string{tasks.SuiteVersionV1, tasks.SuiteVersionV2} {
		list, err := tasks.ListForSuite(suite)
		if err != nil {
			continue
		}
		for _, t := range list {
			if t.ID != "" && !seen[t.ID] {
				seen[t.ID] = true
				ids = append(ids, t.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func candidateIdentifiesOtherScene(dirName, fp string, target sessionSearchTarget) bool {
	if target.taskSlug == "" {
		return false
	}
	normTask := dotNormalizeSessionSeg(target.taskSlug)
	normRun := dotNormalizeSessionSeg(target.runSlug)
	normLeaf := dotNormalizeSessionSeg(target.workLeaf)

	// 1. If dirName encodes <otherTask>/<run>/<workLeaf>, reject unless it matches target's task.
	if target.runSlug != "" && target.workLeaf != "" {
		for _, pair := range [][2]string{{target.runSlug, target.workLeaf}, {normRun, normLeaf}} {
			r, l := pair[0], pair[1]
			if r == "" || l == "" {
				continue
			}
			tail := r + "-" + l
			if (dirName == tail || strings.HasSuffix(dirName, "-"+tail)) && !matchesExactTaskRunSuffixDir(dirName, target) {
				return true
			}
		}
	}

	// 2. If dirName encodes -runs-<otherTask>-<run> or -staging-<otherTask>-<run>, reject when <otherTask> differs.
	for _, r := range []string{target.runSlug, normRun} {
		if r == "" {
			continue
		}
		if rIdx := strings.LastIndex(dirName, "-"+r); rIdx > 0 {
			beforeRun := dirName[:rIdx]
			for _, marker := range []string{"-runs-", "-staging-"} {
				if mIdx := strings.LastIndex(beforeRun, marker); mIdx >= 0 {
					otherTask := beforeRun[mIdx+len(marker):]
					if otherTask != "" && otherTask != target.taskSlug && otherTask != normTask {
						return true
					}
				}
			}
		}
	}

	// 3. Reject if dirName or JSONL filename explicitly carries a different known scene/task ID.
	fileBase := strings.TrimSuffix(filepath.Base(fp), ".jsonl")
	stripRun := func(s string) string {
		if target.runSlug != "" {
			s = strings.ReplaceAll(s, target.runSlug, "")
		}
		if normRun != "" && normRun != target.runSlug {
			s = strings.ReplaceAll(s, normRun, "")
		}
		return s
	}
	strippedDir := stripRun(dirName)
	strippedFile := stripRun(fileBase)
	for _, knownID := range knownBenchmarkTaskIDs() {
		normKnown := dotNormalizeSessionSeg(knownID)
		if knownID == target.taskSlug || normKnown == normTask {
			continue
		}
		if hasBoundedSessionToken(strippedDir, knownID) || hasBoundedSessionToken(strippedDir, normKnown) ||
			hasBoundedSessionToken(strippedFile, knownID) || hasBoundedSessionToken(strippedFile, normKnown) {
			return true
		}
	}
	return false
}

func collectSessionFilesFromDirs(dirs []string, target sessionSearchTarget, winStart, winEnd time.Time) (topFiles []string, subagentFiles []string) {
	seenTop := map[string]bool{}
	seenSubDir := map[string]bool{}
	var subDirs []string
	addSubDir := func(d string) {
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if !seenSubDir[clean] {
			seenSubDir[clean] = true
			subDirs = append(subDirs, clean)
		}
	}

	for _, dir := range dirs {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		sort.Strings(matches)
		dirName := filepath.Base(dir)
		for _, fp := range matches {
			if candidateIdentifiesOtherScene(dirName, fp, target) {
				continue
			}
			st, err := os.Stat(fp)
			if err != nil || st.IsDir() || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
				continue
			}
			canonTop := canonicalizePath(fp)
			if canonTop == "" {
				canonTop = filepath.Clean(fp)
			}
			if candidateIdentifiesOtherScene(filepath.Base(filepath.Dir(canonTop)), canonTop, target) {
				continue
			}
			// Collect sibling subagent directories from both the canonical/real parent path and the
			// observed path before parent deduplication skips aliases, so a lexically earlier alias
			// never hides workers located beside the real parent JSONL.
			addSubDir(strings.TrimSuffix(canonTop, ".jsonl"))
			addSubDir(strings.TrimSuffix(fp, ".jsonl"))

			if seenTop[canonTop] {
				continue
			}
			seenTop[canonTop] = true
			topFiles = append(topFiles, canonTop)
		}
	}

	seenSub := map[string]bool{}
	for _, subDir := range subDirs {
		subMatches, err := filepath.Glob(filepath.Join(subDir, "*.jsonl"))
		if err != nil {
			continue
		}
		for _, sf := range subMatches {
			if filepath.Base(sf) == "changes.jsonl" {
				continue
			}
			canonSub := canonicalizePath(sf)
			if canonSub == "" {
				canonSub = filepath.Clean(sf)
			}
			if seenSub[canonSub] {
				continue
			}
			seenSub[canonSub] = true
			subagentFiles = append(subagentFiles, canonSub)
		}
	}
	sort.Strings(topFiles)
	sort.Strings(subagentFiles)
	return topFiles, subagentFiles
}

func findSessionFilesInBaseExact(base, workDir string, startedAt, endedAt time.Time) (topFiles []string, subagentFiles []string) {
	if strings.TrimSpace(base) == "" || strings.TrimSpace(workDir) == "" {
		return nil, nil
	}
	target := buildSessionSearchTarget(workDir)
	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)

	subdirs := listSessionSubdirs(base)
	var exactPathDirs, exactSuffixDirs []string
	for _, name := range subdirs {
		full := filepath.Join(base, name)
		if matchesExactSessionPathDir(name, target) {
			exactPathDirs = append(exactPathDirs, full)
		} else if matchesExactTaskRunSuffixDir(name, target) {
			exactSuffixDirs = append(exactSuffixDirs, full)
		}
	}
	if len(exactPathDirs) > 0 {
		if top, sub := collectSessionFilesFromDirs(exactPathDirs, target, winStart, winEnd); len(top) > 0 || len(sub) > 0 {
			return top, sub
		}
	}
	if len(exactSuffixDirs) > 0 {
		return collectSessionFilesFromDirs(exactSuffixDirs, target, winStart, winEnd)
	}
	return nil, nil
}

func dirEncodesTaskRunLeafLayout(dirName string, target sessionSearchTarget) bool {
	if target.workLeaf == "" {
		return false
	}
	normLeaf := dotNormalizeSessionSeg(target.workLeaf)
	hasLeaf := strings.HasSuffix(dirName, "-"+target.workLeaf) ||
		(normLeaf != "" && strings.HasSuffix(dirName, "-"+normLeaf))
	if !hasLeaf {
		return false
	}
	if strings.Contains(dirName, "-runs-") || strings.Contains(dirName, "-staging-") {
		return true
	}
	if target.taskSlug != "" {
		normTask := dotNormalizeSessionSeg(target.taskSlug)
		if hasBoundedSessionToken(dirName, target.taskSlug) || (normTask != "" && hasBoundedSessionToken(dirName, normTask)) {
			return true
		}
	}
	return false
}

func matchesFallbackSessionDir(dirName string, target sessionSearchTarget) bool {
	if target.runSlug == "" {
		return false
	}
	if dirEncodesTaskRunLeafLayout(dirName, target) {
		return matchesExactTaskRunSuffixDir(dirName, target)
	}
	normRun := dotNormalizeSessionSeg(target.runSlug)
	normLeaf := dotNormalizeSessionSeg(target.workLeaf)
	for _, pair := range [][2]string{{target.runSlug, target.workLeaf}, {normRun, normLeaf}} {
		r, l := pair[0], pair[1]
		if r == "" {
			continue
		}
		if dirName == r || strings.HasSuffix(dirName, "-"+r) || strings.HasSuffix(dirName, "_"+r) {
			return true
		}
		if l != "" {
			rl := r + "-" + l
			if dirName == rl || strings.HasSuffix(dirName, "-"+rl) || strings.HasSuffix(dirName, "_"+rl) {
				return true
			}
		}
	}
	return false
}

func findSessionFilesInBaseFallback(base, workDir string, startedAt, endedAt time.Time) (topFiles []string, subagentFiles []string) {
	if strings.TrimSpace(base) == "" || strings.TrimSpace(workDir) == "" {
		return nil, nil
	}
	target := buildSessionSearchTarget(workDir)
	if target.runSlug == "" {
		return nil, nil
	}
	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)

	var fallbackDirs []string
	for _, name := range listSessionSubdirs(base) {
		if matchesFallbackSessionDir(name, target) {
			fallbackDirs = append(fallbackDirs, filepath.Join(base, name))
		}
	}
	if len(fallbackDirs) == 0 {
		return nil, nil
	}
	return collectSessionFilesFromDirs(fallbackDirs, target, winStart, winEnd)
}

func findSessionFilesInBase(base, workDir string, startedAt, endedAt time.Time) (topFiles []string, subagentFiles []string) {
	if top, sub := findSessionFilesInBaseExact(base, workDir, startedAt, endedAt); len(top) > 0 || len(sub) > 0 {
		return top, sub
	}
	return findSessionFilesInBaseFallback(base, workDir, startedAt, endedAt)
}

// parseAlexSessionUsage reads alex-harness session JSONL files (parent + subagents) for workDir.
func parseAlexSessionUsage(workDir string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	topFiles, subFiles := findAlexSessionFiles(workDir, startedAt, endedAt)
	return parseOmpStyleUsageFiles(append(append([]string{}, topFiles...), subFiles...))
}

// parseOmpSessionUsage reads omp session JSONL files (parent + subagents) for workDir.
func parseOmpSessionUsage(profile, workDir string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	topFiles, subFiles := findOmpSessionFiles(profile, workDir, startedAt, endedAt)
	return parseOmpStyleUsageFiles(append(append([]string{}, topFiles...), subFiles...))
}

func parseOmpStyleUsageFiles(allFiles []string) *runstore.UsageInfo {
	if len(allFiles) == 0 {
		return nil
	}

	var out runstore.UsageInfo
	var matched bool
	for _, fp := range allFiles {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type    string `json:"type"`
				Message struct {
					Usage struct {
						Input           int64 `json:"input"`
						Output          int64 `json:"output"`
						CacheRead       int64 `json:"cacheRead"`
						CacheWrite      int64 `json:"cacheWrite"`
						ReasoningTokens int64 `json:"reasoningTokens"`
						Cost            struct {
							Total float64 `json:"total"`
						} `json:"cost"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type != "message" {
				continue
			}
			u := rec.Message.Usage
			if u.Input == 0 && u.Output == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.ReasoningTokens == 0 && u.Cost.Total == 0 {
				continue
			}
			matched = true
			out.InputTokens += u.Input + u.CacheWrite
			out.CachedInputTokens += u.CacheRead
			out.OutputTokens += u.Output
			out.ReasoningTokens += u.ReasoningTokens
			out.CostUSD += u.Cost.Total
		}
		_ = f.Close()
	}
	if !matched {
		return nil
	}
	out.TotalTokens = out.InputTokens + out.CachedInputTokens + out.OutputTokens
	if out.CostUSD > 0 {
		out.CostSource = "harness"
	}
	return &out
}

// parseClaudeSessionUsage reads Claude Code JSONL logs for workDir, deduplicating streaming chunks by message.id.
func parseClaudeSessionUsage(workDir string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	encoded := encodeClaudeDir(workDir)
	projDir := filepath.Join(home, ".claude", "projects", encoded)
	candidates, _ := filepath.Glob(filepath.Join(projDir, "*.jsonl"))
	if len(candidates) == 0 {
		candidates, _ = filepath.Glob(filepath.Join(home, ".claude", "projects", "*"+filepath.Base(workDir)+"*", "*.jsonl"))
	}

	winStart := startedAt.Add(-5 * time.Second)
	winEnd := endedAt.Add(15 * time.Second)

	type msgUsage struct {
		in, cacheRead, cacheCreate, out int64
		model                           string
		cost                            float64
	}
	byMsg := map[string]msgUsage{}
	var anonCost float64
	matched := false

	for _, fp := range candidates {
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type         string  `json:"type"`
				CWD          string  `json:"cwd"`
				CostUSD      float64 `json:"costUSD"`
				TotalCostUSD float64 `json:"total_cost_usd"`
				Message      struct {
					ID    string `json:"id"`
					Model string `json:"model"`
					Usage struct {
						InputTokens              int64 `json:"input_tokens"`
						CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
						CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
						OutputTokens             int64 `json:"output_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.CWD != "" && filepath.Clean(rec.CWD) != filepath.Clean(workDir) {
				continue
			}
			if rec.TotalCostUSD > anonCost {
				anonCost = rec.TotalCostUSD
				matched = true
			}
			u := rec.Message.Usage
			if rec.Type == "assistant" && (u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0) {
				matched = true
				key := rec.Message.ID
				if key == "" {
					key = strconv.Itoa(len(byMsg))
				}
				cur := byMsg[key]
				if u.OutputTokens >= cur.out {
					cur.in = u.InputTokens
					cur.cacheCreate = u.CacheCreationInputTokens
					cur.cacheRead = u.CacheReadInputTokens
					cur.out = u.OutputTokens
					if rec.Message.Model != "" {
						cur.model = rec.Message.Model
					}
				}
				if rec.CostUSD > cur.cost {
					cur.cost = rec.CostUSD
				}
				byMsg[key] = cur
			}
		}
		_ = f.Close()
	}
	if !matched {
		return nil
	}
	var out runstore.UsageInfo
	var directCost, tableCost float64
	for _, mu := range byMsg {
		out.InputTokens += mu.in + mu.cacheCreate
		out.CachedInputTokens += mu.cacheRead
		out.OutputTokens += mu.out
		directCost += mu.cost
		if mu.cost == 0 && mu.model != "" {
			if c, ok := estimateWithCacheWrite(mu.model, mu.in, mu.cacheRead, mu.cacheCreate, mu.out, false); ok {
				tableCost += c
			}
		}
	}
	if anonCost > directCost {
		directCost = anonCost
	}
	out.TotalTokens = out.InputTokens + out.CachedInputTokens + out.OutputTokens
	if directCost > 0 {
		out.CostUSD = directCost
		out.CostSource = "harness"
	} else if tableCost > 0 {
		out.CostUSD = tableCost
		out.CostSource = "pricing_table"
	}
	return &out
}

// parseAgySessionUsage reads Antigravity CLI transcripts matching workDir and sums token usage & list-price cost.
func parseAgySessionUsage(workDir, fallbackModel string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)
	cleanWork := filepath.ToSlash(filepath.Clean(workDir))
	// Also match by trailing "<task>/<slug>" run folder in case symlinks differ
	runTail := ""
	if parts := strings.Split(cleanWork, "/"); len(parts) >= 3 && parts[len(parts)-1] == "workspace" {
		runTail = parts[len(parts)-3] + "/" + parts[len(parts)-2]
	}

	var candidates []string
	for _, root := range []string{"antigravity-cli", "antigravity"} {
		m1, _ := filepath.Glob(filepath.Join(home, ".gemini", root, "brain", "*", ".system_generated", "logs", "transcript.jsonl"))
		candidates = append(candidates, m1...)
	}

	var best *runstore.UsageInfo
	for _, fp := range candidates {
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var u runstore.UsageInfo
		var costSum float64
		matchedDir := false
		for sc.Scan() {
			line := sc.Text()
			if !matchedDir {
				if strings.Contains(line, cleanWork) || (runTail != "" && strings.Contains(line, runTail)) {
					matchedDir = true
				}
			}
			if !strings.Contains(line, `"input_tokens"`) {
				continue
			}
			var rec struct {
				Model           string `json:"model"`
				InputTokens     int64  `json:"input_tokens"`
				CacheReadTokens int64  `json:"cache_read_tokens"`
				OutputTokens    int64  `json:"output_tokens"`
				ThinkingTokens  int64  `json:"thinking_tokens"`
			}
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			u.InputTokens += rec.InputTokens
			u.CachedInputTokens += rec.CacheReadTokens
			u.OutputTokens += rec.OutputTokens
			u.ReasoningTokens += rec.ThinkingTokens
			m := rec.Model
			if m == "" {
				m = fallbackModel
			}
			if c, ok := estimateWithCacheWrite(m, rec.InputTokens, rec.CacheReadTokens, 0, rec.OutputTokens, false); ok {
				costSum += c
			}
		}
		_ = f.Close()
		if matchedDir && (u.InputTokens > 0 || u.CachedInputTokens > 0 || u.OutputTokens > 0) {
			u.TotalTokens = u.InputTokens + u.CachedInputTokens + u.OutputTokens
			if costSum > 0 {
				u.CostUSD = round5(costSum)
				u.CostSource = "pricing_table"
			}
			if best == nil || u.TotalTokens > best.TotalTokens {
				cp := u
				best = &cp
			}
		}
	}
	return best
}

// parseCodexSessionUsage reads Codex rollout JSONL logs matching workDir and computes exact
// per-turn token deltas with >272K long-context pricing awareness (matching worthit).
func parseCodexSessionUsage(workDir, fallbackModel string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dayDir := filepath.Join(home, ".codex", "sessions", startedAt.Format("2006"), startedAt.Format("01"), startedAt.Format("02"))
	candidates, _ := filepath.Glob(filepath.Join(dayDir, "*.jsonl"))
	if endedAt.Format("2006-01-02") != startedAt.Format("2006-01-02") {
		endDir := filepath.Join(home, ".codex", "sessions", endedAt.Format("2006"), endedAt.Format("01"), endedAt.Format("02"))
		more, _ := filepath.Glob(filepath.Join(endDir, "*.jsonl"))
		candidates = append(candidates, more...)
	}

	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)
	cleanWork := filepath.Clean(workDir)

	var best *runstore.UsageInfo
	for _, fp := range candidates {
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		cwdMatch := false
		curModel := fallbackModel
		var prevIn, prevCR, prevOut int64
		var hasPrev bool
		var costSum float64
		var last runstore.UsageInfo
		hasTok := false
		for sc.Scan() {
			line := sc.Bytes()
			var header struct {
				Type    string `json:"type"`
				Payload struct {
					Type  string `json:"type"`
					CWD   string `json:"cwd"`
					Model string `json:"model"`
					Info  *struct {
						TotalTokenUsage *struct {
							InputTokens           int64 `json:"input_tokens"`
							CachedInputTokens     int64 `json:"cached_input_tokens"`
							OutputTokens          int64 `json:"output_tokens"`
							ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
							TotalTokens           int64 `json:"total_tokens"`
						} `json:"total_token_usage"`
						LastTokenUsage *struct {
							InputTokens int64 `json:"input_tokens"`
						} `json:"last_token_usage"`
					} `json:"info"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &header) != nil {
				continue
			}
			if header.Type == "session_meta" {
				if filepath.Clean(header.Payload.CWD) == cleanWork {
					cwdMatch = true
				} else if header.Payload.CWD != "" {
					break
				}
			}
			if header.Type == "turn_context" && header.Payload.Model != "" {
				curModel = header.Payload.Model
			}
			if header.Type == "event_msg" && header.Payload.Type == "token_count" && header.Payload.Info != nil && header.Payload.Info.TotalTokenUsage != nil {
				tu := header.Payload.Info.TotalTokenUsage
				if hasPrev && tu.InputTokens == prevIn && tu.CachedInputTokens == prevCR && tu.OutputTokens == prevOut {
					continue
				}
				var dInAll, dCR, dOut int64
				if !hasPrev {
					dInAll, dCR, dOut = tu.InputTokens, tu.CachedInputTokens, tu.OutputTokens
					hasPrev = true
				} else {
					if tu.InputTokens > prevIn {
						dInAll = tu.InputTokens - prevIn
					}
					if tu.CachedInputTokens > prevCR {
						dCR = tu.CachedInputTokens - prevCR
					}
					if tu.OutputTokens > prevOut {
						dOut = tu.OutputTokens - prevOut
					}
				}
				prevIn, prevCR, prevOut = tu.InputTokens, tu.CachedInputTokens, tu.OutputTokens

				dIn := dInAll - dCR
				if dIn < 0 {
					dIn = dInAll
				}
				ctxIn := dInAll
				if header.Payload.Info.LastTokenUsage != nil && header.Payload.Info.LastTokenUsage.InputTokens > 0 {
					ctxIn = header.Payload.Info.LastTokenUsage.InputTokens
				}
				if c, ok := estimateWithCacheWrite(curModel, dIn, dCR, 0, dOut, ctxIn > 272000); ok {
					costSum += c
				}

				nonCached := tu.InputTokens - tu.CachedInputTokens
				if nonCached < 0 {
					nonCached = tu.InputTokens
				}
				last = runstore.UsageInfo{
					InputTokens:       nonCached,
					CachedInputTokens: tu.CachedInputTokens,
					OutputTokens:      tu.OutputTokens,
					ReasoningTokens:   tu.ReasoningOutputTokens,
					TotalTokens:       tu.TotalTokens,
				}
				hasTok = true
			}
		}
		_ = f.Close()
		if cwdMatch && hasTok {
			if costSum > 0 {
				last.CostUSD = round5(costSum)
				last.CostSource = "pricing_table"
			}
			cp := last
			best = &cp
		}
	}
	return best
}

func encodeSessionDir(workDir string) string {
	clean := filepath.Clean(workDir)
	clean = strings.TrimPrefix(clean, "/")
	return strings.ReplaceAll(clean, "/", "-")
}

func encodeClaudeDir(workDir string) string {
	clean := filepath.Clean(workDir)
	clean = strings.ReplaceAll(clean, "/", "-")
	return strings.ReplaceAll(clean, ".", "-")
}

// encodeQwenPathSegment matches Qwen Code 0.29.5's JS sanitizeCwd encoding:
// lowercase on Windows, then replace each UTF-16 code unit outside [A-Za-z0-9] with '-'.
// Supplementary Unicode runes encode as UTF-16 surrogate pairs and therefore produce "--".
func encodeQwenPathSegment(s string) string {
	if runtime.GOOS == "windows" {
		s = strings.ToLower(s)
	}
	units := utf16.Encode([]rune(s))
	var b strings.Builder
	b.Grow(len(units))
	for _, u := range units {
		if (u >= 'A' && u <= 'Z') || (u >= 'a' && u <= 'z') || (u >= '0' && u <= '9') {
			b.WriteByte(byte(u))
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// encodeQwenDir encodes workDir to Qwen Code's ~/.qwen/projects/<encoded>/ directory naming.
func encodeQwenDir(workDir string) string {
	return encodeQwenPathSegment(filepath.Clean(workDir))
}

func canonicalizePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func canonicalWorkDirs(workDir string) []string {
	clean := filepath.Clean(workDir)
	abs, err := filepath.Abs(clean)
	if err != nil {
		abs = clean
	}
	out := []string{abs}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != abs {
			out = append(out, resolved)
		}
	}
	return out
}

// findQwenSessionFiles locates top-level Qwen Code chat JSONL files and nested subagent JSONL
// files under <qwenRuntimeDir>/projects/<encoded>/ created/modified during [startedAt, endedAt].
// When runtimeDir is non-empty (pre-captured before agent launch), it is used directly so post-run
// telemetry never re-reads child-writable settings.json.
func findQwenSessionFiles(workDir, runtimeDir string, startedAt, endedAt time.Time) (topFiles, subagentFiles []string) {
	if workDir == "" {
		return nil, nil
	}
	if runtimeDir == "" {
		runtimeDir = harness.QwenRuntimeDirWithCWD(workDir)
	}
	if runtimeDir == "" {
		return nil, nil
	}
	projectsDir := filepath.Join(runtimeDir, "projects")
	canonDirs := canonicalWorkDirs(workDir)

	var candidates []string
	seenCand := map[string]bool{}
	addChatsFromProjectDir := func(projDir string) {
		chatsDir := filepath.Join(projDir, "chats")
		entries, err := os.ReadDir(chatsDir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			fp := filepath.Join(chatsDir, e.Name())
			if !seenCand[fp] {
				seenCand[fp] = true
				candidates = append(candidates, fp)
			}
		}
	}
	for _, d := range canonDirs {
		addChatsFromProjectDir(filepath.Join(projectsDir, encodeQwenDir(d)))
	}
	if len(candidates) == 0 {
		cleanWork := canonDirs[0]
		runDir := filepath.Dir(cleanWork)
		runSlug := filepath.Base(runDir)
		taskSlug := filepath.Base(filepath.Dir(runDir))
		if projEntries, err := os.ReadDir(projectsDir); err == nil {
			encTask := encodeQwenPathSegment(taskSlug)
			encRun := encodeQwenPathSegment(runSlug)
			if taskSlug != "" && taskSlug != "." && taskSlug != "/" && runSlug != "" && runSlug != "." && runSlug != "/" {
				needle := encTask + "-" + encRun
				for _, e := range projEntries {
					if e.IsDir() && strings.Contains(e.Name(), needle) {
						addChatsFromProjectDir(filepath.Join(projectsDir, e.Name()))
					}
				}
			}
			if len(candidates) == 0 && runSlug != "" && runSlug != "." && runSlug != "/" {
				for _, e := range projEntries {
					if e.IsDir() && strings.Contains(e.Name(), encRun) {
						addChatsFromProjectDir(filepath.Join(projectsDir, e.Name()))
					}
				}
			}
		}
	}
	sort.Strings(candidates)

	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)
	seenTop := map[string]bool{}
	seenSub := map[string]bool{}
	for _, fp := range candidates {
		if seenTop[fp] || !strings.HasSuffix(fp, ".jsonl") {
			continue
		}
		st, err := os.Lstat(fp)
		if err != nil || !st.Mode().IsRegular() || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		matched, err := qwenFileMatchesWorkDir(fp, canonDirs)
		if err != nil || !matched {
			continue
		}
		seenTop[fp] = true
		topFiles = append(topFiles, fp)

		chatsDir := filepath.Dir(fp)
		projDir := filepath.Dir(chatsDir)
		sid := strings.TrimSuffix(filepath.Base(fp), ".jsonl")
		subDir := filepath.Join(projDir, "subagents", sid)
		if entries, err := os.ReadDir(subDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
					continue
				}
				sf := filepath.Join(subDir, e.Name())
				st, lerr := os.Lstat(sf)
				if lerr != nil || !st.Mode().IsRegular() {
					continue
				}
				if !seenSub[sf] {
					seenSub[sf] = true
					subagentFiles = append(subagentFiles, sf)
				}
			}
		}
	}
	sort.Strings(subagentFiles)
	return topFiles, subagentFiles
}

func collectQwenCandidateRuntimeDirs(primary string, dirs []string) []string {
	var out []string
	seen := map[string]bool{}
	seenReal := map[string]bool{}
	add := func(d string) {
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if seen[clean] {
			return
		}
		if realPath, err := filepath.EvalSymlinks(clean); err == nil && realPath != "" {
			realClean := filepath.Clean(realPath)
			if seenReal[realClean] {
				return
			}
			seenReal[realClean] = true
		}
		seen[clean] = true
		out = append(out, d)
	}
	for _, d := range dirs {
		add(d)
	}
	add(primary)
	return out
}

// findQwenSessionFilesInDirs searches a deduplicated list of candidate Qwen runtime base
// directories and returns session files only when exactly one candidate directory contains
// matching sessions for workDir in [startedAt, endedAt]; zero or multiple matching candidate
// directories fail closed with (nil, nil).
func findQwenSessionFilesInDirs(workDir string, runtimeDirs []string, startedAt, endedAt time.Time) (topFiles, subagentFiles []string) {
	if workDir == "" {
		return nil, nil
	}
	candidates := collectQwenCandidateRuntimeDirs("", runtimeDirs)
	if len(candidates) == 0 {
		rtDir := harness.QwenRuntimeDirWithCWD(workDir)
		if rtDir == "" {
			return nil, nil
		}
		candidates = []string{rtDir}
	}
	if len(candidates) == 1 {
		return findQwenSessionFiles(workDir, candidates[0], startedAt, endedAt)
	}
	var matchedTop, matchedSub []string
	matchedDirs := 0
	for _, rtDir := range candidates {
		top, sub := findQwenSessionFiles(workDir, rtDir, startedAt, endedAt)
		if len(top) > 0 || len(sub) > 0 {
			matchedDirs++
			if matchedDirs > 1 {
				return nil, nil
			}
			matchedTop, matchedSub = top, sub
		}
	}
	if matchedDirs != 1 {
		return nil, nil
	}
	return matchedTop, matchedSub
}

// qwenFileMatchesWorkDir requires positive workspace evidence: at least one JSONL record carries a
// non-empty cwd matching canonWorkDirs, and no record carries a conflicting cwd.
func qwenFileMatchesWorkDir(fp string, canonWorkDirs []string) (bool, error) {
	raw, err := tasks.ReadBoundedRegularFileInDir(filepath.Dir(fp), filepath.Base(fp), maxQwenSessionFileBytes)
	if err != nil {
		return false, err
	}

	want := make(map[string]bool, len(canonWorkDirs))
	for _, d := range canonWorkDirs {
		if d != "" {
			want[filepath.Clean(d)] = true
		}
	}
	if len(want) == 0 {
		return false, nil
	}

	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	matched := false
	for sc.Scan() {
		var rec struct {
			CWD string `json:"cwd"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil {
			continue
		}
		cwd := strings.TrimSpace(rec.CWD)
		if cwd == "" {
			continue
		}
		canonCWD := canonicalizePath(cwd)
		absCWD, err := filepath.Abs(cwd)
		if err != nil {
			absCWD = filepath.Clean(cwd)
		}
		if want[canonCWD] || want[filepath.Clean(absCWD)] {
			matched = true
		} else {
			return false, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	return matched, nil
}

// parseQwenSessionUsage reads Qwen Code assistant usageMetadata across top-level and subagent
// JSONL files, deduplicating by uuid and preserving totalTokenCount-only records.
func parseQwenSessionUsage(workDir string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	return parseQwenSessionUsageWithRuntimeDir(workDir, "", startedAt, endedAt)
}

func parseQwenSessionUsageWithRuntimeDir(workDir, runtimeDir string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	return parseQwenSessionUsageWithRuntimeDirs(workDir, collectQwenCandidateRuntimeDirs(runtimeDir, nil), startedAt, endedAt)
}

func parseQwenSessionUsageWithRuntimeDirs(workDir string, runtimeDirs []string, startedAt, endedAt time.Time) *runstore.UsageInfo {
	topFiles, subFiles := findQwenSessionFilesInDirs(workDir, runtimeDirs, startedAt, endedAt)
	allFiles := append(append([]string{}, topFiles...), subFiles...)
	if len(allFiles) == 0 {
		return nil
	}

	type qwenUsage struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
		TotalTokenCount         int64 `json:"totalTokenCount"`
	}

	var out runstore.UsageInfo
	matched := false
	seenUUID := map[string]bool{}
	for _, fp := range allFiles {
		raw, err := tasks.ReadBoundedRegularFileInDir(filepath.Dir(fp), filepath.Base(fp), maxQwenSessionFileBytes)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type          string     `json:"type"`
				UUID          string     `json:"uuid"`
				UsageMetadata *qwenUsage `json:"usageMetadata"`
				Message       struct {
					UsageMetadata *qwenUsage `json:"usageMetadata"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type != "assistant" {
				continue
			}
			u := rec.UsageMetadata
			if u == nil {
				u = rec.Message.UsageMetadata
			}
			if u == nil {
				continue
			}
			if u.PromptTokenCount <= 0 && u.CandidatesTokenCount <= 0 && u.ThoughtsTokenCount <= 0 && u.CachedContentTokenCount <= 0 && u.TotalTokenCount <= 0 {
				continue
			}
			if rec.UUID != "" {
				if seenUUID[rec.UUID] {
					continue
				}
				seenUUID[rec.UUID] = true
			}
			matched = true
			cached := u.CachedContentTokenCount
			if cached < 0 {
				cached = 0
			}
			uncached := u.PromptTokenCount - cached
			if uncached < 0 {
				uncached = 0
			}
			candidates := u.CandidatesTokenCount
			if candidates < 0 {
				candidates = 0
			}
			thoughts := u.ThoughtsTokenCount
			if thoughts < 0 {
				thoughts = 0
			}
			out.InputTokens += uncached
			out.CachedInputTokens += cached
			out.OutputTokens += candidates
			out.ReasoningTokens += thoughts

			recTotal := u.TotalTokenCount
			if recTotal <= 0 {
				recTotal = uncached + cached + candidates
			}
			out.TotalTokens += recTotal
		}
	}
	if !matched {
		return nil
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.InputTokens + out.CachedInputTokens + out.OutputTokens
	}
	return &out
}

// EstimateCloudCostUSD computes an estimated API USD cost from token counts using published
// list prices ($ per 1M tokens, aligned with worthit core/prices.json) when a harness
// reports tokens without a direct dollar total.
func EstimateCloudCostUSD(model string, inputTok, cachedTok, outputTok int64) (float64, bool) {
	return estimateWithCacheWrite(model, inputTok, cachedTok, 0, outputTok, false)
}

func estimateWithCacheWrite(model string, inputTok, cacheReadTok, cacheWriteTok, outputTok int64, longCtx bool) (float64, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if slash := strings.LastIndex(m, "/"); slash >= 0 {
		m = m[slash+1:]
	}
	for _, suf := range []string{"-minimal", "-low", "-medium", "-high", "-xhigh", "-max"} {
		if strings.HasSuffix(m, suf) {
			m = strings.TrimSuffix(m, suf)
			break
		}
	}
	type rate struct {
		in, cacheRead, cacheWrite, out float64
		lcIn, lcCacheRead, lcOut       float64
	}
	var r rate
	matched := true
	switch {
	case strings.Contains(m, "claude-opus-5-5"):
		r = rate{in: 4.0, cacheRead: 0.20, cacheWrite: 5.0, out: 20.0}
	case strings.Contains(m, "claude-opus-5") || strings.Contains(m, "claude-opus-4-5") || strings.Contains(m, "claude-opus-4-6") || strings.Contains(m, "claude-opus-4-7") || strings.Contains(m, "claude-opus-4-8"):
		r = rate{in: 5.0, cacheRead: 0.50, cacheWrite: 6.25, out: 25.0}
	case strings.Contains(m, "claude-sonnet-5"):
		r = rate{in: 2.0, cacheRead: 0.10, cacheWrite: 2.50, out: 10.0}
	case strings.Contains(m, "claude-sonnet-4") || strings.Contains(m, "sonnet"):
		r = rate{in: 3.0, cacheRead: 0.30, cacheWrite: 3.75, out: 15.0}
	case strings.Contains(m, "claude-haiku-5-5"):
		r = rate{in: 0.10, cacheRead: 0.01, cacheWrite: 0.125, out: 0.50}
	case strings.Contains(m, "haiku"):
		r = rate{in: 1.0, cacheRead: 0.10, cacheWrite: 1.25, out: 5.0}
	case strings.Contains(m, "opus"):
		r = rate{in: 5.0, cacheRead: 0.50, cacheWrite: 6.25, out: 25.0}
	case strings.Contains(m, "deepseek"):
		r = rate{in: 0.27, cacheRead: 0.07, cacheWrite: 0.27, out: 1.10}
	case strings.Contains(m, "gemini-4"):
		r = rate{in: 2.0, cacheRead: 0.10, cacheWrite: 2.0, out: 10.0}
	case strings.Contains(m, "gemini") && strings.Contains(m, "flash"):
		r = rate{in: 0.15, cacheRead: 0.0375, cacheWrite: 0.15, out: 0.60}
	case strings.Contains(m, "gemini"):
		r = rate{in: 2.0, cacheRead: 0.10, cacheWrite: 2.0, out: 10.0}
	case strings.Contains(m, "gpt-6"):
		r = rate{in: 2.0, cacheRead: 0.10, cacheWrite: 2.50, out: 10.0, lcIn: 4.0, lcCacheRead: 0.20, lcOut: 15.0}
	case strings.Contains(m, "gpt-5"):
		r = rate{in: 2.0, cacheRead: 0.20, cacheWrite: 2.50, out: 10.0}
	case strings.Contains(m, "gpt-4o-mini") || strings.Contains(m, "o4-mini"):
		r = rate{in: 0.60, cacheRead: 0.15, cacheWrite: 0.60, out: 2.40}
	case strings.Contains(m, "gpt-4o") || strings.Contains(m, "o3"):
		r = rate{in: 2.50, cacheRead: 1.25, cacheWrite: 2.50, out: 10.0}
	case strings.Contains(m, "qwen"):
		r = rate{in: 0.40, cacheRead: 0.10, cacheWrite: 0.40, out: 1.60}
	default:
		matched = false
	}
	if !matched {
		return 0, false
	}
	inR, crR, outR := r.in, r.cacheRead, r.out
	if longCtx && r.lcIn > 0 {
		inR, crR, outR = r.lcIn, r.lcCacheRead, r.lcOut
	}
	cwR := r.cacheWrite
	if cwR == 0 {
		cwR = inR
	}
	usd := (float64(inputTok)*inR + float64(cacheReadTok)*crR + float64(cacheWriteTok)*cwR + float64(outputTok)*outR) / 1e6
	return usd, usd > 0
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
func round5(v float64) float64 { return math.Round(v*100000) / 100000 }

// CollectOrchestration inspects harness session logs and the workspace source tree to measure
// real subagent parallelism, batched tool execution, modular architecture, and effective tok/s.
func CollectOrchestration(opts TelemetryOpts, startedAt, endedAt time.Time, wallS float64, usage *runstore.UsageInfo, suiteID string, suiteConc int) *runstore.OrchestrationInfo {
	var out *runstore.OrchestrationInfo
	switch strings.ToLower(strings.TrimSpace(opts.Harness)) {
	case "alex", "alex-harness":
		top, sub := findAlexSessionFiles(opts.WorkDir, startedAt, endedAt)
		out = parseAlexOrchestrationFiles(top, sub)
	case "omp":
		top, sub := findOmpSessionFiles(opts.Profile, opts.WorkDir, startedAt, endedAt)
		out = parseOmpOrchestrationFiles(top, sub)
	case "qwen", "qwen-code":
		out = parseQwenOrchestrationWithRuntimeDirs(opts.WorkDir, collectQwenCandidateRuntimeDirs(opts.QwenRuntimeDir, opts.QwenRuntimeDirs), startedAt, endedAt)
	case "claude":
		out = parseClaudeOrchestration(opts.WorkDir, startedAt, endedAt)
	case "codex":
		out = parseCodexOrchestration(opts.WorkDir, startedAt, endedAt)
	case "agy":
		out = parseAgyOrchestration(opts.WorkDir, startedAt, endedAt)
	}
	if out == nil {
		out = &runstore.OrchestrationInfo{}
	}
	if strings.TrimSpace(out.OrchestratorModel) != "" {
		out.OrchestratorModelSource = "parsed"
	}
	if v := strings.TrimSpace(opts.OrchestratorModel); v != "" {
		out.OrchestratorModel = v
		out.OrchestratorModelSource = "explicit"
	}
	if v := strings.TrimSpace(opts.WorkerModel); v != "" {
		out.WorkerModel = v
	}
	if v := strings.TrimSpace(opts.VerifierModel); v != "" {
		out.VerifierModel = v
	}

	if opts.WorkDir != "" {
		out.ModularFilesCreated = countModularFiles(opts.WorkDir)
	}
	if suiteID != "" {
		out.SuiteID = suiteID
	}
	if suiteConc > 0 {
		out.SuiteConcurrency = suiteConc
	}
	if usage != nil && usage.OutputTokens > 0 && wallS > 0 {
		out.EffectiveTokPerSec = round1(float64(usage.OutputTokens) / wallS)
	}
	if out.Source == "" && out.ModularFilesCreated > 0 {
		out.Source = "workspace"
	}

	if out.SuiteID == "" && out.SuiteConcurrency == 0 && out.SubagentsSpawned == 0 &&
		out.MaxParallelSubagents == 0 && out.ParallelToolBatches == 0 && out.ToolCallsTotal == 0 &&
		out.ModularFilesCreated == 0 && out.EffectiveTokPerSec == 0 &&
		out.OrchestratorModel == "" && out.WorkerModel == "" && out.VerifierModel == "" &&
		out.SubagentsSucceeded == 0 && out.SubagentsFailed == 0 &&
		out.WorkerHandoffs == 0 && out.Escalations == 0 &&
		out.VerifierRounds == 0 && out.VerifierRescues == 0 {
		return nil
	}
	return out
}

type alexTaskBenchEntry struct {
	ID        string `json:"id"`
	TaskID    string `json:"task_id"`
	AttemptID string `json:"attempt_id"`
	Outcome   string `json:"outcome"`
	Status    string `json:"status"`
}

type alexSummaryFields struct {
	OrchestratorModel    string          `json:"orchestrator_model"`
	WorkerModel          string          `json:"worker_model"`
	VerifierModel        string          `json:"verifier_model"`
	SubagentsSpawned     *int            `json:"subagents_spawned"`
	MaxParallelSubagents *int            `json:"max_parallel_subagents"`
	ParallelToolBatches  *int            `json:"parallel_tool_batches"`
	ToolCallsTotal       *int            `json:"tool_calls_total"`
	SubagentsSucceeded   *int            `json:"subagents_succeeded"`
	SubagentsFailed      *int            `json:"subagents_failed"`
	WorkerHandoffs       *int            `json:"worker_handoffs"`
	Escalations          *int            `json:"escalations"`
	VerifierRounds       *int            `json:"verifier_rounds"`
	VerifierRescues      *int            `json:"verifier_rescues"`
	TaskBench            json.RawMessage `json:"task_bench"`
}

func parseAlexTerminalOutcome(recType, outcome, status string) string {
	val := strings.ToLower(strings.TrimSpace(outcome))
	if val == "" {
		val = strings.ToLower(strings.TrimSpace(status))
	}
	switch val {
	case "succeeded", "success", "completed", "passed", "done", "ok":
		return "succeeded"
	case "failed", "failure", "error", "errored", "timeout", "timed_out", "cancelled", "canceled", "aborted", "rejected":
		return "failed"
	case "":
		switch recType {
		case "worker_completed", "subagent_completed", "task_completed":
			return "succeeded"
		case "worker_failed", "subagent_failed", "task_failed":
			return "failed"
		}
	}
	return ""
}

type alexTaskBenchObject struct {
	SubagentsSpawned     *int                 `json:"subagents_spawned"`
	MaxParallelSubagents *int                 `json:"max_parallel_subagents"`
	SubagentsSucceeded   *int                 `json:"subagents_succeeded"`
	SubagentsFailed      *int                 `json:"subagents_failed"`
	Entries              []alexTaskBenchEntry `json:"entries"`
	Tasks                []alexTaskBenchEntry `json:"tasks"`
}

func parseAlexOrchestrationFiles(topFiles, subFiles []string) *runstore.OrchestrationInfo {
	if len(topFiles) == 0 && len(subFiles) == 0 {
		return nil
	}
	out := parseOmpOrchestrationFiles(topFiles, subFiles)
	hasMetrics := out != nil
	if out == nil {
		out = &runstore.OrchestrationInfo{}
	}

	type taskBenchKey struct {
		taskID    string
		attemptID string
	}
	taskBenchKeys := map[taskBenchKey]bool{}
	detailedTaskBenchTasks := map[string]bool{}
	detailedOutcomes := map[taskBenchKey]string{}
	detailedTasks := map[string]bool{}
	taskOnlyOutcomes := map[string]string{}
	anonTaskBenchSeq := 0
	var handoffs, escalations, verifierRounds, verifierRescues int
	summaryOverrides := map[*int]int{}
	taskBenchOverrides := map[*int]int{}

	recordOutcome := func(tk, ak, term string) {
		if term == "" {
			return
		}
		hasMetrics = true
		if ak != "" {
			detailedOutcomes[taskBenchKey{taskID: tk, attemptID: ak}] = term
			if tk != "" {
				detailedTasks[tk] = true
			}
		} else if tk != "" {
			taskOnlyOutcomes[tk] = term
		}
	}

	applyRoles := func(src *alexSummaryFields) {
		if src == nil {
			return
		}
		if v := strings.TrimSpace(src.OrchestratorModel); v != "" {
			out.OrchestratorModel = v
		}
		if v := strings.TrimSpace(src.WorkerModel); v != "" {
			out.WorkerModel = v
		}
		if v := strings.TrimSpace(src.VerifierModel); v != "" {
			out.VerifierModel = v
		}
	}
	applySummary := func(src *alexSummaryFields) {
		if src == nil {
			return
		}
		applyRoles(src)
		for _, pair := range []struct {
			dst *int
			ptr *int
		}{
			{&out.SubagentsSpawned, src.SubagentsSpawned},
			{&out.MaxParallelSubagents, src.MaxParallelSubagents},
			{&out.ParallelToolBatches, src.ParallelToolBatches},
			{&out.ToolCallsTotal, src.ToolCallsTotal},
			{&out.SubagentsSucceeded, src.SubagentsSucceeded},
			{&out.SubagentsFailed, src.SubagentsFailed},
			{&out.WorkerHandoffs, src.WorkerHandoffs},
			{&out.Escalations, src.Escalations},
			{&out.VerifierRounds, src.VerifierRounds},
			{&out.VerifierRescues, src.VerifierRescues},
		} {
			if pair.ptr != nil {
				hasMetrics = true
				summaryOverrides[pair.dst] = *pair.ptr
			}
		}
	}
	applyTaskBenchObjectCounters := func(obj *alexTaskBenchObject) {
		if obj == nil {
			return
		}
		for _, pair := range []struct {
			dst *int
			ptr *int
		}{
			{&out.SubagentsSpawned, obj.SubagentsSpawned},
			{&out.MaxParallelSubagents, obj.MaxParallelSubagents},
			{&out.SubagentsSucceeded, obj.SubagentsSucceeded},
			{&out.SubagentsFailed, obj.SubagentsFailed},
		} {
			if pair.ptr != nil {
				hasMetrics = true
				taskBenchOverrides[pair.dst] = *pair.ptr
			}
		}
	}
	incCount := func(n int) int {
		if n > 0 {
			return n
		}
		return 1
	}
	applyTaskBenchEntries := func(entries []alexTaskBenchEntry) {
		if len(entries) == 0 {
			return
		}
		for _, e := range entries {
			hasMetrics = true
			tk := strings.TrimSpace(e.TaskID)
			if tk == "" {
				tk = strings.TrimSpace(e.ID)
			}
			ak := strings.TrimSpace(e.AttemptID)
			if tk == "" && ak == "" {
				anonTaskBenchSeq++
				tk = fmt.Sprintf("__task_bench_anon_%d", anonTaskBenchSeq)
			}
			taskBenchKeys[taskBenchKey{taskID: tk, attemptID: ak}] = true
			if tk != "" && ak != "" {
				detailedTaskBenchTasks[tk] = true
			}
			if term := parseAlexTerminalOutcome("", e.Outcome, e.Status); term != "" {
				recordOutcome(tk, ak, term)
			}
		}
	}
	applyTaskBench := func(raw json.RawMessage) {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return
		}
		switch trimmed[0] {
		case '[':
			var entries []alexTaskBenchEntry
			if json.Unmarshal(trimmed, &entries) == nil {
				applyTaskBenchEntries(entries)
			}
		case '{':
			var obj alexTaskBenchObject
			if json.Unmarshal(trimmed, &obj) == nil {
				applyTaskBenchObjectCounters(&obj)
				applyTaskBenchEntries(obj.Entries)
				applyTaskBenchEntries(obj.Tasks)
			}
		}
	}

	// Scan top-level session logs separately from subagent logs so child run_summary events
	// (which report 0 subagents_spawned for the child itself) never clobber the parent's
	// authoritative summaryOverrides.
	for _, batch := range []struct {
		files []string
		isTop bool
	}{
		{files: topFiles, isTop: true},
		{files: subFiles, isTop: false},
	} {
		for _, fp := range batch.files {
			f, err := os.Open(fp)
			if err != nil {
				continue
			}
			rd := bufio.NewReader(f)
			for {
				line, rerr := rd.ReadBytes('\n')
				if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
					var rec struct {
						Type          string             `json:"type"`
						Role          string             `json:"role"`
						Model         string             `json:"model"`
						TaskID        string             `json:"task_id"`
						AttemptID     string             `json:"attempt_id"`
						Outcome       string             `json:"outcome"`
						Status        string             `json:"status"`
						Count         int                `json:"count"`
						Rescued       bool               `json:"rescued"`
						Orchestration *alexSummaryFields `json:"orchestration"`
						Summary       *alexSummaryFields `json:"summary"`
						Data          *alexSummaryFields `json:"data"`
						alexSummaryFields
					}
					if json.Unmarshal(trimmed, &rec) == nil {
						recType := strings.ToLower(strings.TrimSpace(rec.Type))
						isRoleEvent := false
						isSummaryEvent := false
						switch recType {
						case "session", "session_meta", "run_start", "run_meta",
							"role_model", "role_config", "model_config":
							isRoleEvent = true
						case "orchestration", "orchestration_summary", "telemetry_summary",
							"alex_summary", "session_summary", "run_summary", "summary":
							isRoleEvent = true
							isSummaryEvent = true
						case "worker_outcome", "subagent_outcome", "worker_result", "subagent_result",
							"task_outcome", "worker_done", "subagent_done", "worker_end", "subagent_end",
							"task_end", "worker_completed", "worker_failed", "subagent_completed",
							"subagent_failed", "task_completed", "task_failed":
							isRoleEvent = true
							tk, ak := strings.TrimSpace(rec.TaskID), strings.TrimSpace(rec.AttemptID)
							if tk != "" || ak != "" {
								if term := parseAlexTerminalOutcome(recType, rec.Outcome, rec.Status); term != "" {
									recordOutcome(tk, ak, term)
								}
							}
						case "worker_handoff", "subagent_handoff", "handoff":
							isRoleEvent = true
							hasMetrics = true
							handoffs += incCount(rec.Count)
						case "escalation", "worker_escalation", "subagent_escalation":
							isRoleEvent = true
							hasMetrics = true
							escalations += incCount(rec.Count)
						case "verifier_round", "verification_round", "verify_round", "verifier_result":
							isRoleEvent = true
							hasMetrics = true
							verifierRounds += incCount(rec.Count)
							if rec.Rescued || strings.EqualFold(strings.TrimSpace(rec.Outcome), "rescued") ||
								strings.EqualFold(strings.TrimSpace(rec.Status), "rescued") {
								verifierRescues++
							}
						case "verifier_rescue":
							isRoleEvent = true
							hasMetrics = true
							verifierRescues += incCount(rec.Count)
						}
						if isRoleEvent && (batch.isTop || !isSummaryEvent) {
							applyRoles(&rec.alexSummaryFields)
							applyRoles(rec.Orchestration)
							applyRoles(rec.Data)
							applyRoles(rec.Summary)
							if recType == "role_model" || recType == "role_config" || recType == "model_config" {
								if m := strings.TrimSpace(rec.Model); m != "" {
									switch strings.ToLower(strings.TrimSpace(rec.Role)) {
									case "orchestrator":
										out.OrchestratorModel = m
									case "worker":
										out.WorkerModel = m
									case "verifier":
										out.VerifierModel = m
									}
								}
							}
						}
						if isSummaryEvent && batch.isTop {
							applySummary(&rec.alexSummaryFields)
							applySummary(rec.Orchestration)
							applySummary(rec.Data)
							applySummary(rec.Summary)
							applyTaskBench(rec.TaskBench)
							if rec.Orchestration != nil {
								applyTaskBench(rec.Orchestration.TaskBench)
							}
							if rec.Data != nil {
								applyTaskBench(rec.Data.TaskBench)
							}
							if rec.Summary != nil {
								applyTaskBench(rec.Summary.TaskBench)
							}
						}
					}
				}
				if rerr != nil {
					break
				}
			}
			_ = f.Close()
		}
	}

	hasRoles := out.OrchestratorModel != "" || out.WorkerModel != "" || out.VerifierModel != ""
	if !hasMetrics && !hasRoles {
		return nil
	}
	if hasMetrics {
		out.Source = "alex"
	} else {
		out.Source = ""
	}

	uniqueTaskBenchCount := 0
	for k := range taskBenchKeys {
		if k.attemptID == "" && detailedTaskBenchTasks[k.taskID] {
			continue
		}
		uniqueTaskBenchCount++
	}
	if uniqueTaskBenchCount > out.SubagentsSpawned {
		out.SubagentsSpawned = uniqueTaskBenchCount
		if out.MaxParallelSubagents == 0 {
			out.MaxParallelSubagents = 1
		}
	}
	for _, term := range detailedOutcomes {
		if term == "succeeded" {
			out.SubagentsSucceeded++
		} else if term == "failed" {
			out.SubagentsFailed++
		}
	}
	for tk, term := range taskOnlyOutcomes {
		if detailedTasks[tk] {
			continue
		}
		if term == "succeeded" {
			out.SubagentsSucceeded++
		} else if term == "failed" {
			out.SubagentsFailed++
		}
	}
	out.WorkerHandoffs = handoffs
	out.Escalations = escalations
	out.VerifierRounds = verifierRounds
	out.VerifierRescues = verifierRescues
	for dst, val := range taskBenchOverrides {
		if _, explicitOnParent := summaryOverrides[dst]; !explicitOnParent {
			*dst = val
		}
	}
	for dst, val := range summaryOverrides {
		*dst = val
	}
	return out
}

func isSubagentToolName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "task", "agent", "dispatch_agent", "spawn_agent", "spawn_agents_on_csv", "invoke_subagent", "subagent":
		return true
	default:
		return false
	}
}

func parseOmpOrchestrationFiles(topFiles, subFiles []string) *runstore.OrchestrationInfo {
	if len(topFiles) == 0 && len(subFiles) == 0 {
		return nil
	}
	var out runstore.OrchestrationInfo
	out.Source = "omp"

	for _, fp := range topFiles {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type    string `json:"type"`
				Message struct {
					Role    string `json:"role"`
					Content []struct {
						Type      string          `json:"type"`
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type != "message" || rec.Message.Role != "assistant" {
				continue
			}
			toolCallsInTurn := 0
			subagentsInTurn := 0
			for _, c := range rec.Message.Content {
				if c.Type != "toolCall" {
					continue
				}
				toolCallsInTurn++
				out.ToolCallsTotal++
				if isSubagentToolName(c.Name) {
					n := 1
					if len(c.Arguments) > 0 {
						var args struct {
							Tasks []json.RawMessage `json:"tasks"`
						}
						if json.Unmarshal(c.Arguments, &args) == nil && len(args.Tasks) > 0 {
							n = len(args.Tasks)
						}
					}
					subagentsInTurn += n
				}
			}
			if subagentsInTurn > 0 {
				out.SubagentsSpawned += subagentsInTurn
				if subagentsInTurn > out.MaxParallelSubagents {
					out.MaxParallelSubagents = subagentsInTurn
				}
			}
			if subagentsInTurn >= 2 || toolCallsInTurn >= 2 {
				out.ParallelToolBatches++
			}
		}
		_ = f.Close()
	}

	// Count subagent tool calls too and use subagent log count as a verified floor.
	for _, fp := range subFiles {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type    string `json:"type"`
				Message struct {
					Role    string `json:"role"`
					Content []struct {
						Type string `json:"type"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type != "message" || rec.Message.Role != "assistant" {
				continue
			}
			inTurn := 0
			for _, c := range rec.Message.Content {
				if c.Type == "toolCall" {
					inTurn++
					out.ToolCallsTotal++
				}
			}
			if inTurn >= 2 {
				out.ParallelToolBatches++
			}
		}
		_ = f.Close()
	}

	if len(subFiles) > out.SubagentsSpawned {
		out.SubagentsSpawned = len(subFiles)
		if out.MaxParallelSubagents == 0 {
			out.MaxParallelSubagents = 1
		}
	}
	if out.ToolCallsTotal == 0 && out.SubagentsSpawned == 0 && out.ParallelToolBatches == 0 && len(subFiles) == 0 {
		return nil
	}
	return &out
}

func parseQwenOrchestration(workDir string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	return parseQwenOrchestrationWithRuntimeDir(workDir, "", startedAt, endedAt)
}

func parseQwenOrchestrationWithRuntimeDir(workDir, runtimeDir string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	return parseQwenOrchestrationWithRuntimeDirs(workDir, collectQwenCandidateRuntimeDirs(runtimeDir, nil), startedAt, endedAt)
}

func parseQwenOrchestrationWithRuntimeDirs(workDir string, runtimeDirs []string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	topFiles, subFiles := findQwenSessionFilesInDirs(workDir, runtimeDirs, startedAt, endedAt)
	if len(topFiles) == 0 && len(subFiles) == 0 {
		return nil
	}
	out := runstore.OrchestrationInfo{Source: "qwen"}
	seenUUID := map[string]bool{}

	type qwenRecord struct {
		Type       string `json:"type"`
		UUID       string `json:"uuid"`
		AgentRunID string `json:"agentRunId"`
		AgentRound int    `json:"agentRound"`
		Message    struct {
			Parts []struct {
				FunctionCall *struct {
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"message"`
	}

	for _, fp := range topFiles {
		raw, err := tasks.ReadBoundedRegularFileInDir(filepath.Dir(fp), filepath.Base(fp), maxQwenSessionFileBytes)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec qwenRecord
			if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" {
				continue
			}
			if rec.UUID != "" {
				if seenUUID[rec.UUID] {
					continue
				}
				seenUUID[rec.UUID] = true
			}
			toolCallsInTurn := 0
			subagentsInTurn := 0
			for _, part := range rec.Message.Parts {
				if part.FunctionCall == nil {
					continue
				}
				toolCallsInTurn++
				out.ToolCallsTotal++
				if isSubagentToolName(part.FunctionCall.Name) {
					subagentsInTurn++
				}
			}
			if subagentsInTurn > 0 {
				out.SubagentsSpawned += subagentsInTurn
				if subagentsInTurn > out.MaxParallelSubagents {
					out.MaxParallelSubagents = subagentsInTurn
				}
			}
			if toolCallsInTurn >= 2 || subagentsInTurn >= 2 {
				out.ParallelToolBatches++
			}
		}
	}

	type childRoundKey struct {
		runID string
		round int
	}
	validSubFiles := 0
	for _, fp := range subFiles {
		raw, err := tasks.ReadBoundedRegularFileInDir(filepath.Dir(fp), filepath.Base(fp), maxQwenSessionFileBytes)
		if err != nil {
			continue
		}
		validSubFiles++
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		roundCalls := map[childRoundKey]int{}
		consecCalls := 0
		flushConsec := func() {
			if consecCalls >= 2 {
				out.ParallelToolBatches++
			}
			consecCalls = 0
		}
		for sc.Scan() {
			var rec qwenRecord
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type == "tool_result" || rec.Type == "user" {
				flushConsec()
				continue
			}
			if rec.Type != "assistant" {
				continue
			}
			if rec.UUID != "" {
				if seenUUID[rec.UUID] {
					continue
				}
				seenUUID[rec.UUID] = true
			}
			inRec := 0
			for _, part := range rec.Message.Parts {
				if part.FunctionCall != nil {
					inRec++
					out.ToolCallsTotal++
				}
			}
			if rec.AgentRound > 0 {
				flushConsec()
				if inRec > 0 {
					roundCalls[childRoundKey{runID: rec.AgentRunID, round: rec.AgentRound}] += inRec
				}
				continue
			}
			if inRec == 0 {
				continue
			}
			consecCalls += inRec
		}
		flushConsec()
		for _, count := range roundCalls {
			if count >= 2 {
				out.ParallelToolBatches++
			}
		}
	}

	if validSubFiles > out.SubagentsSpawned {
		out.SubagentsSpawned = validSubFiles
		if out.MaxParallelSubagents == 0 {
			out.MaxParallelSubagents = 1
		}
	}
	if out.ToolCallsTotal == 0 && out.SubagentsSpawned == 0 && out.ParallelToolBatches == 0 && validSubFiles == 0 {
		return nil
	}
	return &out
}

func parseClaudeOrchestration(workDir string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	encoded := encodeClaudeDir(workDir)
	projDir := filepath.Join(home, ".claude", "projects", encoded)
	candidates, _ := filepath.Glob(filepath.Join(projDir, "*.jsonl"))
	if len(candidates) == 0 {
		candidates, _ = filepath.Glob(filepath.Join(home, ".claude", "projects", "*"+filepath.Base(workDir)+"*", "*.jsonl"))
	}
	winStart := startedAt.Add(-5 * time.Second)
	winEnd := endedAt.Add(15 * time.Second)
	var files []string
	for _, fp := range candidates {
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		files = append(files, fp)
	}
	return parseClaudeOrchestrationFiles(files, workDir)
}

func parseClaudeOrchestrationFiles(files []string, workDir string) *runstore.OrchestrationInfo {
	if len(files) == 0 {
		return nil
	}
	type turnTools struct {
		seenIDs   map[string]string // tool_use id -> name
		anonCount int
		anonSubs  int
	}
	byMsg := map[string]*turnTools{}
	matched := false

	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var rec struct {
				Type    string `json:"type"`
				CWD     string `json:"cwd"`
				Message struct {
					ID      string `json:"id"`
					Content []struct {
						Type string `json:"type"`
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" {
				continue
			}
			if workDir != "" && rec.CWD != "" && filepath.Clean(rec.CWD) != filepath.Clean(workDir) {
				continue
			}
			key := rec.Message.ID
			if key == "" {
				key = strconv.Itoa(len(byMsg))
			}
			tt := byMsg[key]
			if tt == nil {
				tt = &turnTools{seenIDs: map[string]string{}}
				byMsg[key] = tt
			}
			for _, c := range rec.Message.Content {
				if c.Type != "tool_use" {
					continue
				}
				matched = true
				if c.ID != "" {
					tt.seenIDs[c.ID] = c.Name
				} else {
					tt.anonCount++
					if isSubagentToolName(c.Name) {
						tt.anonSubs++
					}
				}
			}
		}
		_ = f.Close()
	}
	if !matched {
		return nil
	}
	out := &runstore.OrchestrationInfo{Source: "claude"}
	for _, tt := range byMsg {
		turnCalls := len(tt.seenIDs) + tt.anonCount
		turnSubs := tt.anonSubs
		for _, name := range tt.seenIDs {
			if isSubagentToolName(name) {
				turnSubs++
			}
		}
		out.ToolCallsTotal += turnCalls
		out.SubagentsSpawned += turnSubs
		if turnSubs > out.MaxParallelSubagents {
			out.MaxParallelSubagents = turnSubs
		}
		if turnSubs >= 2 || turnCalls >= 2 {
			out.ParallelToolBatches++
		}
	}
	return out
}

func parseCodexOrchestration(workDir string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dayDir := filepath.Join(home, ".codex", "sessions", startedAt.Format("2006"), startedAt.Format("01"), startedAt.Format("02"))
	candidates, _ := filepath.Glob(filepath.Join(dayDir, "*.jsonl"))
	if endedAt.Format("2006-01-02") != startedAt.Format("2006-01-02") {
		endDir := filepath.Join(home, ".codex", "sessions", endedAt.Format("2006"), endedAt.Format("01"), endedAt.Format("02"))
		more, _ := filepath.Glob(filepath.Join(endDir, "*.jsonl"))
		candidates = append(candidates, more...)
	}
	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)
	var files []string
	for _, fp := range candidates {
		st, err := os.Stat(fp)
		if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
			continue
		}
		files = append(files, fp)
	}
	return parseCodexOrchestrationFiles(files, workDir)
}

func parseCodexOrchestrationFiles(files []string, workDir string) *runstore.OrchestrationInfo {
	if len(files) == 0 {
		return nil
	}
	cleanWork := ""
	if workDir != "" {
		cleanWork = filepath.Clean(workDir)
	}
	var best *runstore.OrchestrationInfo
	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		cwdMatch := cleanWork == ""
		out := runstore.OrchestrationInfo{Source: "codex"}
		batchCalls := 0
		batchSubs := 0
		flushBatch := func() {
			if batchCalls >= 2 || batchSubs >= 2 {
				out.ParallelToolBatches++
			}
			if batchSubs > out.MaxParallelSubagents {
				out.MaxParallelSubagents = batchSubs
			}
			batchCalls = 0
			batchSubs = 0
		}
		for sc.Scan() {
			var rec struct {
				Type    string `json:"type"`
				Payload struct {
					Type string `json:"type"`
					CWD  string `json:"cwd"`
					Name string `json:"name"`
				} `json:"payload"`
			}
			if json.Unmarshal(sc.Bytes(), &rec) != nil {
				continue
			}
			if rec.Type == "session_meta" {
				if cleanWork != "" {
					if filepath.Clean(rec.Payload.CWD) == cleanWork {
						cwdMatch = true
					} else if rec.Payload.CWD != "" {
						cwdMatch = false
						break
					}
				}
			}
			if rec.Type == "response_item" {
				if rec.Payload.Type == "function_call" {
					out.ToolCallsTotal++
					batchCalls++
					if isSubagentToolName(rec.Payload.Name) {
						out.SubagentsSpawned++
						batchSubs++
					}
				} else if rec.Payload.Type == "function_call_output" || rec.Payload.Type == "message" {
					flushBatch()
				}
			}
		}
		flushBatch()
		_ = f.Close()
		if cwdMatch && out.ToolCallsTotal > 0 {
			if best == nil || out.ToolCallsTotal > best.ToolCallsTotal {
				cp := out
				best = &cp
			}
		}
	}
	return best
}

func parseAgyOrchestration(workDir string, startedAt, endedAt time.Time) *runstore.OrchestrationInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	winStart := startedAt.Add(-10 * time.Second)
	winEnd := endedAt.Add(30 * time.Second)
	var files []string
	for _, root := range []string{"antigravity-cli", "antigravity"} {
		m1, _ := filepath.Glob(filepath.Join(home, ".gemini", root, "brain", "*", ".system_generated", "logs", "transcript.jsonl"))
		for _, fp := range m1 {
			st, err := os.Stat(fp)
			if err != nil || st.ModTime().Before(winStart) || st.ModTime().After(winEnd) {
				continue
			}
			files = append(files, fp)
		}
	}
	return parseAgyOrchestrationFiles(files, workDir)
}

func parseAgyOrchestrationFiles(files []string, workDir string) *runstore.OrchestrationInfo {
	if len(files) == 0 {
		return nil
	}
	cleanWork := ""
	runTail := ""
	if workDir != "" {
		cleanWork = filepath.ToSlash(filepath.Clean(workDir))
		if parts := strings.Split(cleanWork, "/"); len(parts) >= 3 && parts[len(parts)-1] == "workspace" {
			runTail = parts[len(parts)-3] + "/" + parts[len(parts)-2]
		}
	}
	var best *runstore.OrchestrationInfo
	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		matchedDir := cleanWork == ""
		out := runstore.OrchestrationInfo{Source: "agy"}
		for sc.Scan() {
			line := sc.Text()
			if !matchedDir {
				if strings.Contains(line, cleanWork) || (runTail != "" && strings.Contains(line, runTail)) {
					matchedDir = true
				}
			}
			if !strings.Contains(line, `"tool_calls"`) {
				continue
			}
			var rec struct {
				Type      string `json:"type"`
				ToolCalls []struct {
					Name string `json:"name"`
				} `json:"tool_calls"`
			}
			if json.Unmarshal([]byte(line), &rec) != nil || len(rec.ToolCalls) == 0 {
				continue
			}
			turnCalls := len(rec.ToolCalls)
			turnSubs := 0
			for _, tc := range rec.ToolCalls {
				if isSubagentToolName(tc.Name) {
					turnSubs++
				}
			}
			out.ToolCallsTotal += turnCalls
			out.SubagentsSpawned += turnSubs
			if turnSubs > out.MaxParallelSubagents {
				out.MaxParallelSubagents = turnSubs
			}
			if turnSubs >= 2 || turnCalls >= 2 {
				out.ParallelToolBatches++
			}
		}
		_ = f.Close()
		if matchedDir && out.ToolCallsTotal > 0 {
			if best == nil || out.ToolCallsTotal > best.ToolCallsTotal {
				cp := out
				best = &cp
			}
		}
	}
	return best
}

// HasModularSourceTree reports whether workDir/src exists as a directory so callers can
// distinguish an unavailable/unarchived workspace source tree from an explicit zero count.
func HasModularSourceTree(workDir string) bool {
	if strings.TrimSpace(workDir) == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(workDir, "src"))
	return err == nil && st.IsDir()
}

// countModularFiles counts distinct first-party scene source modules created under workDir/src/
// excluding starter boilerplate files (main.js and realism/* harness helpers).
func countModularFiles(workDir string) int {
	if !HasModularSourceTree(workDir) {
		return 0
	}
	srcDir := filepath.Join(workDir, "src")
	exts := map[string]bool{
		".js": true, ".mjs": true, ".ts": true, ".glsl": true, ".wgsl": true,
	}
	starter := map[string]bool{
		"main.js":             true,
		"realism/contract.js": true,
		"realism/prng.js":     true,
		"realism/rail.js":     true,
	}
	count := 0
	_ = filepath.WalkDir(srcDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !exts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if starter[rel] {
			return nil
		}
		count++
		return nil
	})
	return count
}
