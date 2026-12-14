package voicegate

import (
	"encoding/binary"
	"math"
)

const (
	// SampleRateHz is the negotiated studio.voice.v2 PCM16 sample rate (24 kHz mono).
	SampleRateHz = 24_000
	// HopSamples is the exact input_audio.append frame size in studio.rs (400 samples = 16.67 ms).
	HopSamples = 400
	// HopBytes is the exact byte length of one input_audio.append frame (800 bytes).
	HopBytes = HopSamples * 2
	// OutputChunkSamples is the 100 ms output_audio.delta frame size (2400 samples).
	OutputChunkSamples = 2400
	// OutputChunkBytes is the 100 ms output_audio.delta byte size (4800 bytes).
	OutputChunkBytes = OutputChunkSamples * 2
)

// EncodePCM16LE converts mono int16 samples into little-endian PCM16 bytes.
func EncodePCM16LE(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// DecodePCM16LE converts little-endian PCM16 bytes into mono int16 samples.
func DecodePCM16LE(raw []byte) []int16 {
	n := len(raw) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	return out
}

// ComputeRMS returns the root-mean-square amplitude of PCM16 samples.
func ComputeRMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		v := float64(s)
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// ComputeSNRdB returns 20*log10(rms(signal)/rms(noise)). Returns +Inf if noise is zero and signal > 0.
func ComputeSNRdB(signal, noise []int16) float64 {
	rmsS := ComputeRMS(signal)
	rmsN := ComputeRMS(noise)
	if rmsN == 0 {
		if rmsS == 0 {
			return 0
		}
		return math.Inf(1)
	}
	if rmsS == 0 {
		return math.Inf(-1)
	}
	return 20.0 * math.Log10(rmsS/rmsN)
}

// SynthesizeSpeechLikePCM generates a deterministic voiced-speech-like PCM16 waveform at sampleRate
// with realistic fundamental pitch contour, formant harmonics, and syllabic amplitude modulation.
// Different seeds and locales produce distinct pitch/formant contours while remaining 100% reproducible.
func SynthesizeSpeechLikePCM(seed uint64, locale string, durationMs int, sampleRate int) []int16 {
	if durationMs <= 0 || sampleRate <= 0 {
		return nil
	}
	n := (durationMs * sampleRate) / 1000
	out := make([]int16, n)

	// Deterministic LCG state derived from seed and locale.
	state := seed ^ 0x9E3779B97F4A7C15
	for i := 0; i < len(locale); i++ {
		state = state*6364136223846793005 + uint64(locale[i]) + 1442695040888963407
	}
	nextRand := func() float64 {
		state = state*6364136223846793005 + 1442695040888963407
		// Map upper 32 bits to [-1, 1].
		u := float64(state>>32) / float64(1<<32)
		return u*2.0 - 1.0
	}

	// Locale-dependent base pitch and formant centers.
	baseF0 := 145.0
	syllableRate := 4.8
	if locale == "pt-BR" {
		baseF0 = 165.0
		syllableRate = 5.2
	}
	baseF0 += (nextRand() * 22.0)
	f1 := 520.0 + nextRand()*90.0
	f2 := 1480.0 + nextRand()*180.0
	f3 := 2550.0 + nextRand()*220.0

	var phase0, phase1, phase2, phase3 float64
	sr := float64(sampleRate)
	fadeSamples := int(0.015 * sr)
	if fadeSamples > n/4 {
		fadeSamples = n / 4
	}

	for i := 0; i < n; i++ {
		t := float64(i) / sr
		// Smooth prosodic pitch inflection.
		f0 := baseF0 * (1.0 + 0.08*math.Sin(2.0*math.Pi*1.7*t) + 0.04*math.Cos(2.0*math.Pi*0.6*t))
		phase0 += 2.0 * math.Pi * f0 / sr
		phase1 += 2.0 * math.Pi * (f1 + 40.0*math.Sin(2.0*math.Pi*2.3*t)) / sr
		phase2 += 2.0 * math.Pi * (f2 + 70.0*math.Cos(2.0*math.Pi*1.9*t)) / sr
		phase3 += 2.0 * math.Pi * f3 / sr

		// Syllabic modulation envelope (stays voiced across syllables with realistic modulation).
		syllable := 0.65 + 0.35*math.Sin(2.0*math.Pi*syllableRate*t)
		voiced := 0.45*math.Sin(phase0) +
			0.30*math.Sin(phase1) +
			0.16*math.Sin(phase2) +
			0.07*math.Sin(phase3) +
			0.02*nextRand()

		amp := 9000.0 * syllable * voiced
		if fadeSamples > 0 {
			if i < fadeSamples {
				amp *= 0.5 * (1.0 - math.Cos(math.Pi*float64(i)/float64(fadeSamples)))
			} else if i >= n-fadeSamples {
				rem := n - 1 - i
				amp *= 0.5 * (1.0 - math.Cos(math.Pi*float64(rem)/float64(fadeSamples)))
			}
		}
		out[i] = clampInt16(amp)
	}
	return out
}

// SimulateEchoPath passes far-end TTS playback through a deterministic acoustic echo channel
// (propagation delay + room gain + mild single-pole low-pass coloring).
func SimulateEchoPath(farEnd []int16, delaySamples int, gain float64) []int16 {
	if len(farEnd) == 0 {
		return nil
	}
	if delaySamples < 0 {
		delaySamples = 0
	}
	out := make([]int16, len(farEnd))
	const alpha = 0.88 // gentle acoustic cabinet coloring
	var prev float64
	for i := 0; i < len(farEnd); i++ {
		srcIdx := i - delaySamples
		if srcIdx < 0 {
			continue
		}
		x := float64(farEnd[srcIdx]) * gain
		y := alpha*x + (1.0-alpha)*prev
		prev = y
		out[i] = clampInt16(y)
	}
	return out
}

// MixAtSNR mixes farEndEcho (interference) and nearEndSpeech (desired signal) so that
// the near-end speech RMS relative to farEndEcho RMS equals snrDB (e.g., 0, -3, +6 dB).
// If nearEndSpeech is empty, returns a copy of farEndEcho (echo-only control clip).
func MixAtSNR(farEndEcho []int16, nearEndSpeech []int16, snrDB float64) []int16 {
	n := len(farEndEcho)
	if len(nearEndSpeech) > n {
		n = len(nearEndSpeech)
	}
	if n == 0 {
		return nil
	}
	out := make([]int16, n)
	if len(nearEndSpeech) == 0 {
		copy(out, farEndEcho)
		return out
	}

	rmsEcho := ComputeRMS(farEndEcho)
	rmsNear := ComputeRMS(nearEndSpeech)
	scale := 1.0
	if rmsEcho > 0 && rmsNear > 0 {
		targetNearRMS := rmsEcho * math.Pow(10.0, snrDB/20.0)
		scale = targetNearRMS / rmsNear
	}

	for i := 0; i < n; i++ {
		var e, s float64
		if i < len(farEndEcho) {
			e = float64(farEndEcho[i])
		}
		if i < len(nearEndSpeech) {
			s = float64(nearEndSpeech[i]) * scale
		}
		out[i] = clampInt16(e + s)
	}
	return out
}

func clampInt16(v float64) int16 {
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(math.Round(v))
}

// EchoCancellerVAD implements a deterministic NLMS acoustic echo canceller + near-end
// double-talk VAD operating on 400-sample (16.67 ms @ 24 kHz) microphone hops.
type EchoCancellerVAD struct {
	taps            int
	weights         []float64
	refHist         []float64
	mu              float64
	onsetHops       int
	activeRun       int
	bargeInActive   bool
	residualFloor   float64
	erleRatioThresh float64
}

// NewEchoCancellerVAD constructs an NLMS echo canceller + double-talk detector.
// Filter length covers up to ~12 ms (288 taps @ 24 kHz) of acoustic speaker-to-mic delay.
func NewEchoCancellerVAD() *EchoCancellerVAD {
	const taps = 288
	return &EchoCancellerVAD{
		taps:            taps,
		weights:         make([]float64, taps),
		refHist:         make([]float64, taps),
		mu:              0.35,
		onsetHops:       3, // 3 * 16.67 ms = 50 ms onset confirmation
		residualFloor:   420.0,
		erleRatioThresh: 0.22,
	}
}

// HopDecision is the per-frame output of EchoCancellerVAD.ProcessHop.
type HopDecision struct {
	Residual        []int16
	ResidualRMS     float64
	FarEndRMS       float64
	Suppressed      bool
	BargeInDetected bool
	DoubleTalk      bool
}

// ProcessHop cancels correlated far-end echo from micFrame using farEndRef and detects
// uncorrelated near-end human speech (double-talk barge-in) while suppressing pure echo.
func (a *EchoCancellerVAD) ProcessHop(micFrame, farEndRef []int16) HopDecision {
	n := len(micFrame)
	residual := make([]int16, n)
	var resSq, refSq float64

	// First pass: evaluate current NLMS echo prediction error on this hop before deciding
	// whether to adapt filter weights (freeze adaptation during strong double-talk).
	predErr := make([]float64, n)
	histCopy := make([]float64, a.taps)
	copy(histCopy, a.refHist)

	for i := 0; i < n; i++ {
		var r float64
		if i < len(farEndRef) {
			r = float64(farEndRef[i])
		}
		refSq += r * r
		// Shift reference delay line.
		copy(histCopy[1:], histCopy[:a.taps-1])
		histCopy[0] = r

		var yHat float64
		for k := 0; k < a.taps; k++ {
			yHat += a.weights[k] * histCopy[k]
		}
		e := float64(micFrame[i]) - yHat
		predErr[i] = e
		resSq += e * e
	}

	preResRMS := 0.0
	farRMS := 0.0
	if n > 0 {
		preResRMS = math.Sqrt(resSq / float64(n))
		farRMS = math.Sqrt(refSq / float64(n))
	}

	// Determine if far-end is active and whether this hop looks like echo-only vs double-talk.
	// Allow rapid adaptation when weights are cold or when residual is bounded; freeze if strong double-talk.
	weightsEnergy := 0.0
	for _, w := range a.weights {
		weightsEnergy += w * w
	}
	coldFilter := weightsEnergy < 1e-4
	strongDoubleTalk := !coldFilter && farRMS > 150.0 && preResRMS > math.Max(a.residualFloor, farRMS*0.30)

	// Second pass: run NLMS step (updating weights only when not in strong double-talk) and emit residual.
	resSq = 0
	for i := 0; i < n; i++ {
		var r float64
		if i < len(farEndRef) {
			r = float64(farEndRef[i])
		}
		copy(a.refHist[1:], a.refHist[:a.taps-1])
		a.refHist[0] = r

		var yHat, norm float64
		for k := 0; k < a.taps; k++ {
			rk := a.refHist[k]
			yHat += a.weights[k] * rk
			norm += rk * rk
		}
		e := float64(micFrame[i]) - yHat
		if !strongDoubleTalk && norm > 1e4 {
			step := a.mu * e / (norm + 1e5)
			for k := 0; k < a.taps; k++ {
				a.weights[k] += step * a.refHist[k]
			}
		}
		residual[i] = clampInt16(e)
		resSq += e * e
	}

	resRMS := 0.0
	if n > 0 {
		resRMS = math.Sqrt(resSq / float64(n))
	}

	// Double-talk / near-end voice onset decision:
	// - When far-end is active: require residual RMS above both absolute floor and ERLE ratio threshold.
	// - When far-end is silent: standard energy threshold.
	farActive := farRMS > 150.0
	var hopVoiced bool
	if farActive {
		// Ignore the initial convergence transient (~3 hops) when echo path first engages.
		hopVoiced = !coldFilter && resRMS > a.residualFloor && (resRMS/farRMS) > a.erleRatioThresh
	} else {
		hopVoiced = resRMS > a.residualFloor
	}

	if hopVoiced {
		a.activeRun++
	} else {
		a.activeRun = 0
	}

	newlyTriggered := false
	if a.activeRun >= a.onsetHops && !a.bargeInActive {
		a.bargeInActive = true
		newlyTriggered = true
	}

	return HopDecision{
		Residual:        residual,
		ResidualRMS:     resRMS,
		FarEndRMS:       farRMS,
		Suppressed:      farActive && !hopVoiced,
		BargeInDetected: newlyTriggered || a.bargeInActive,
		DoubleTalk:      farActive && hopVoiced,
	}
}

// DetectMidWordClip inspects a completed TTS PCM buffer (24 kHz mono) for audio continuity defects:
// empty audio, severe sustained digital clipping (>15% full-scale samples), or an abrupt high-energy
// mid-word cutoff at the final 2 ms (48 samples) without natural decay or edge tapering.
func DetectMidWordClip(samples []int16, sampleRate int) (bool, string) {
	if len(samples) == 0 {
		return true, "empty pcm buffer"
	}
	if sampleRate <= 0 {
		return true, "invalid sample rate"
	}
	// Check for all-zero (silent) output.
	rms := ComputeRMS(samples)
	if rms < 1.0 {
		return true, "all-zero silent pcm buffer"
	}
	// Check for sustained full-scale digital clipping.
	clipped := 0
	for _, s := range samples {
		if s >= math.MaxInt16-1 || s <= math.MinInt16+1 {
			clipped++
		}
	}
	if float64(clipped)/float64(len(samples)) > 0.15 {
		return true, "excessive digital clipping (>15% full-scale)"
	}
	// Check tail edge: studio.rs applies a 6 ms cosine taper or natural speech decays toward 0;
	// an abrupt cut mid-word with huge terminal jump (>12000) on the very last sample indicates a mid-word clip.
	last := math.Abs(float64(samples[len(samples)-1]))
	if len(samples) >= 48 && last > 12000 && last > rms*2.0 {
		return true, "abrupt untapered high-energy tail cutoff"
	}
	return false, ""
}
