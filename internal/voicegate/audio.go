package voicegate

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

const (
	// SampleRateHz is the negotiated studio.voice.v2 PCM16 sample rate (24 kHz mono).
	SampleRateHz = 24_000
	// HopSamples is the exact input_audio.append frame size in studio.rs (400 samples = 16.67 ms).
	HopSamples = 400
	// HopBytes is the exact byte length of one input_audio.append frame (800 bytes).
	HopBytes = HopSamples * 2
	// DefaultHopDuration is the real-time duration of one 400-sample hop at 24 kHz (~16.67 ms).
	DefaultHopDuration = time.Second * HopSamples / SampleRateHz
	// OutputChunkSamples is the 100 ms output_audio.delta frame size (2400 samples).
	OutputChunkSamples = 2400
	// OutputChunkBytes is the 100 ms output_audio.delta byte size (4800 bytes).
	OutputChunkBytes = OutputChunkSamples * 2
	// MinAnalyzableSpeechMs is the minimum non-truncated cue duration required for G-V4 continuity checks.
	MinAnalyzableSpeechMs = 100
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

// DecodePCM16LEStrict validates non-empty, 2-byte-aligned PCM16LE payloads before decoding.
func DecodePCM16LEStrict(raw []byte) ([]int16, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("empty pcm16 payload")
	}
	if len(raw)%2 != 0 {
		return nil, fmt.Errorf("unaligned pcm16 payload length %d", len(raw))
	}
	return DecodePCM16LE(raw), nil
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

// LoadMonoWAV24k parses a standard PCM16 RIFF/WAV file (mono or stereo averaged to mono)
// and linearly resamples to 24 kHz mono PCM16 if needed.
func LoadMonoWAV24k(path string) ([]int16, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read wav %q: %w", path, err)
	}
	if len(raw) < 44 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, fmt.Errorf("invalid wav header")
	}
	var (
		audioFormat   uint16
		numChannels   uint16
		sampleRate    uint32
		bitsPerSample uint16
		dataChunk     []byte
	)
	off := 12
	for off+8 <= len(raw) {
		id := string(raw[off : off+4])
		size := int(binary.LittleEndian.Uint32(raw[off+4 : off+8]))
		off += 8
		if size < 0 || off+size > len(raw) {
			return nil, fmt.Errorf("truncated wav chunk %q", id)
		}
		body := raw[off : off+size]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, fmt.Errorf("short wav fmt chunk")
			}
			audioFormat = binary.LittleEndian.Uint16(body[0:2])
			numChannels = binary.LittleEndian.Uint16(body[2:4])
			sampleRate = binary.LittleEndian.Uint32(body[4:8])
			bitsPerSample = binary.LittleEndian.Uint16(body[14:16])
		case "data":
			dataChunk = body
		}
		off += size
		if size%2 == 1 && off < len(raw) {
			off++
		}
	}
	if audioFormat != 1 || bitsPerSample != 16 || numChannels == 0 || sampleRate < 8000 || sampleRate > 96000 {
		return nil, fmt.Errorf("unsupported wav format: fmt=%d ch=%d sr=%d bps=%d", audioFormat, numChannels, sampleRate, bitsPerSample)
	}
	if len(dataChunk) == 0 || len(dataChunk)%(int(numChannels)*2) != 0 {
		return nil, fmt.Errorf("invalid wav data chunk length %d", len(dataChunk))
	}
	frames := len(dataChunk) / (int(numChannels) * 2)
	mono := make([]int16, frames)
	for i := 0; i < frames; i++ {
		var sum int32
		for c := 0; c < int(numChannels); c++ {
			pos := (i*int(numChannels) + c) * 2
			sum += int32(int16(binary.LittleEndian.Uint16(dataChunk[pos : pos+2])))
		}
		mono[i] = int16(sum / int32(numChannels))
	}
	if int(sampleRate) == SampleRateHz {
		return mono, nil
	}
	outLen := int(math.Round(float64(len(mono)) * float64(SampleRateHz) / float64(sampleRate)))
	if outLen <= 0 {
		return nil, fmt.Errorf("empty resampled wav")
	}
	out := make([]int16, outLen)
	ratio := float64(sampleRate) / float64(SampleRateHz)
	for i := 0; i < outLen; i++ {
		src := float64(i) * ratio
		idx := int(src)
		frac := src - float64(idx)
		if idx >= len(mono)-1 {
			out[i] = mono[len(mono)-1]
		} else {
			v := float64(mono[idx])*(1.0-frac) + float64(mono[idx+1])*frac
			out[i] = clampInt16(v)
		}
	}
	return out, nil
}

// TrimSilenceEdges removes leading and trailing silent hops (RMS < minRMS) so
// concatenated multi-pause probe segments preserve exact inter-segment silence gaps.
func TrimSilenceEdges(samples []int16, hopSamples int, minRMS float64) []int16 {
	if hopSamples <= 0 {
		hopSamples = HopSamples
	}
	nHops := len(samples) / hopSamples
	if nHops == 0 {
		return nil
	}
	first, last := -1, -1
	for h := 0; h < nHops; h++ {
		if ComputeRMS(samples[h*hopSamples:(h+1)*hopSamples]) >= minRMS {
			if first < 0 {
				first = h
			}
			last = h
		}
	}
	if first < 0 {
		return nil
	}
	trimmed := append([]int16(nil), samples[first*hopSamples:(last+1)*hopSamples]...)
	fade := min(len(trimmed)/4, SampleRateHz/200) // up to 5 ms smooth edge taper
	for i := 0; i < fade; i++ {
		w := 0.5 * (1.0 - math.Cos(math.Pi*float64(i)/float64(fade)))
		trimmed[i] = clampInt16(float64(trimmed[i]) * w)
		j := len(trimmed) - 1 - i
		trimmed[j] = clampInt16(float64(trimmed[j]) * w)
	}
	return trimmed
}

// SynthesizeWordBoundaryProbePCM generates a realistic two-word spoken utterance separated by
// a brief natural inter-word micro-pause (~130 ms, well below studio.rs's 467 ms VAD hang time)
// to verify word-boundary VAD continuity without mid-word splitting.
func SynthesizeWordBoundaryProbePCM(seed uint64, locale string, sampleRate int) []int16 {
	w1 := SynthesizeSpeechLikePCM(seed, locale, 260, sampleRate)
	pause := make([]int16, (130*sampleRate)/1000)
	w2 := SynthesizeSpeechLikePCM(seed+97, locale, 280, sampleRate)
	out := make([]int16, 0, len(w1)+len(pause)+len(w2))
	out = append(out, w1...)
	out = append(out, pause...)
	out = append(out, w2...)
	return out
}

// FindActiveVoiceOffset locates the earliest hop-aligned sample offset in samples where at least
// minHops consecutive hops have RMS >= minRMS (avoiding leading silence or edge fade-in).
func FindActiveVoiceOffset(samples []int16, minHops, hopSamples int, minRMS float64) int {
	if hopSamples <= 0 || minHops <= 0 {
		return 0
	}
	totalHops := len(samples) / hopSamples
	run := 0
	for h := 0; h < totalHops; h++ {
		seg := samples[h*hopSamples : (h+1)*hopSamples]
		if ComputeRMS(seg) >= minRMS {
			run++
			if run >= minHops {
				return (h - minHops + 1) * hopSamples
			}
		} else {
			run = 0
		}
	}
	return -1
}

// FindActiveVoiceWindow locates the earliest hop-aligned sample offset for a window of
// (prefixHops + overlapHops) hops in real natural speech (which may contain leading silence
// and brief 16-33 ms consonant/plosive micro-pauses). It prefers a strictly uninterrupted voiced run
// via FindActiveVoiceOffset, then checks strict sub-window onset/energy, and finally allows strong
// natural speech windows where >= 75% of hops are actively voiced (RMS >= 150) and overall window
// RMS is strong speech (>= max(windowMinRMS, 400)) — never accepting silent or sparse windows.
// Returns -1 if no valid non-silent voiced window exists.
func FindActiveVoiceWindow(samples []int16, prefixHops, overlapHops, hopSamples int, windowMinRMS, hopMinRMS float64) int {
	totalHops := prefixHops + overlapHops
	if hopSamples <= 0 || totalHops <= 0 || len(samples) < totalHops*hopSamples {
		return -1
	}
	if off := FindActiveVoiceOffset(samples, totalHops, hopSamples, windowMinRMS); off >= 0 {
		return off
	}
	nHops := len(samples) / hopSamples
	hopRMS := make([]float64, nHops)
	for h := 0; h < nHops; h++ {
		hopRMS[h] = ComputeRMS(samples[h*hopSamples : (h+1)*hopSamples])
	}
	onsetCheckHops := 3
	if overlapHops < onsetCheckHops {
		onsetCheckHops = overlapHops
	}

	for startHop := 0; startHop+totalHops <= nHops; startHop++ {
		if hopRMS[startHop] < hopMinRMS {
			continue
		}
		ovStartHop := startHop + prefixHops
		if prefixHops > 0 {
			if ComputeRMS(samples[startHop*hopSamples:ovStartHop*hopSamples]) < windowMinRMS {
				continue
			}
			prefixVoiced := 0
			for h := startHop; h < ovStartHop; h++ {
				if hopRMS[h] >= hopMinRMS {
					prefixVoiced++
				}
			}
			if prefixVoiced*10 < prefixHops*6 {
				continue
			}
		}
		if overlapHops > 0 {
			if hopRMS[ovStartHop] < hopMinRMS {
				continue
			}
			ovEndHop := startHop + totalHops
			if ComputeRMS(samples[ovStartHop*hopSamples:ovEndHop*hopSamples]) < windowMinRMS {
				continue
			}
			if onsetCheckHops > 0 && ComputeRMS(samples[ovStartHop*hopSamples:(ovStartHop+onsetCheckHops)*hopSamples]) < windowMinRMS {
				continue
			}
			ovVoiced := 0
			for h := ovStartHop; h < ovEndHop; h++ {
				if hopRMS[h] >= hopMinRMS {
					ovVoiced++
				}
			}
			if ovVoiced*10 < overlapHops*7 {
				continue
			}
		}
		return startHop * hopSamples
	}

	// Pass 3: Natural speech with brief 16-33 ms consonant/plosive dips inside sentences.
	// Strictly require window start on an actively voiced hop, >= 75% actively voiced hops,
	// and strong overall window RMS (>= 400 for raw speech, >= windowMinRMS for echo-scaled clips)
	// plus non-silent prefix/overlap sub-windows so MixAtSNRExact and VerifyExercisedMixSNR always hold.
	strongWinMin := windowMinRMS
	activeHopMin := hopMinRMS
	if windowMinRMS >= 300.0 {
		if strongWinMin < 400.0 {
			strongWinMin = 400.0
		}
		if activeHopMin < 150.0 {
			activeHopMin = 150.0
		}
	}
	for startHop := 0; startHop+totalHops <= nHops; startHop++ {
		if hopRMS[startHop] < activeHopMin {
			continue
		}
		winStart := startHop * hopSamples
		winEnd := (startHop + totalHops) * hopSamples
		if ComputeRMS(samples[winStart:winEnd]) < strongWinMin {
			continue
		}
		totalVoiced := 0
		for h := startHop; h < startHop+totalHops; h++ {
			if hopRMS[h] >= activeHopMin {
				totalVoiced++
			}
		}
		if totalVoiced*4 < totalHops*3 {
			continue
		}
		ovStartHop := startHop + prefixHops
		if prefixHops > 0 {
			if ComputeRMS(samples[winStart:ovStartHop*hopSamples]) < windowMinRMS {
				continue
			}
			prefixVoiced := 0
			for h := startHop; h < ovStartHop; h++ {
				if hopRMS[h] >= activeHopMin {
					prefixVoiced++
				}
			}
			if prefixVoiced*10 < prefixHops*6 {
				continue
			}
		}
		if overlapHops > 0 {
			ovEndHop := startHop + totalHops
			if ComputeRMS(samples[ovStartHop*hopSamples:ovEndHop*hopSamples]) < windowMinRMS {
				continue
			}
			if onsetCheckHops > 0 && ComputeRMS(samples[ovStartHop*hopSamples:(ovStartHop+onsetCheckHops)*hopSamples]) < math.Max(100.0, windowMinRMS*0.75) {
				continue
			}
			ovVoiced := 0
			for h := ovStartHop; h < ovEndHop; h++ {
				if hopRMS[h] >= activeHopMin {
					ovVoiced++
				}
			}
			if ovVoiced*4 < overlapHops*3 {
				continue
			}
		}
		return winStart
	}
	return -1
}

// MixAtSNRExact mixes farEndEcho and nearEndSpeech over their hop-aligned overlap so that EVERY
// exercised prefix of k >= 1 hops achieves exact pre-AEC SNR within +-0.5 dB of snrDB without
// silent windows or int16 clipping. Brief natural micro-pauses (16.67 ms hops dipping below rms=50)
// inside an actively voiced speech window are handled smoothly via cumulative-energy tracking
// while truly silent/sparse windows and clipped mixes are strictly rejected.
// Returns (mixed, scaledNear, err).
func MixAtSNRExact(farEndEcho []int16, nearEndSpeech []int16, snrDB float64, hopSamples int) ([]int16, []int16, error) {
	if hopSamples <= 0 {
		hopSamples = HopSamples
	}
	n := len(farEndEcho)
	if len(nearEndSpeech) < n {
		n = len(nearEndSpeech)
	}
	n = (n / hopSamples) * hopSamples
	if n < hopSamples {
		return nil, nil, fmt.Errorf("overlap window too short (%d samples)", n)
	}
	winRmsE := ComputeRMS(farEndEcho[:n])
	winRmsN := ComputeRMS(nearEndSpeech[:n])
	if winRmsE < 100.0 {
		return nil, nil, fmt.Errorf("silent far-end echo window (rms=%.2f)", winRmsE)
	}
	if winRmsN < 100.0 {
		return nil, nil, fmt.Errorf("silent near-end speech window (rms=%.2f)", winRmsN)
	}

	hops := n / hopSamples
	voicedEchoHops := 0
	voicedNearHops := 0
	for h := 0; h < hops; h++ {
		s := h * hopSamples
		e := s + hopSamples
		if ComputeRMS(farEndEcho[s:e]) >= 50.0 {
			voicedEchoHops++
		}
		if ComputeRMS(nearEndSpeech[s:e]) >= 50.0 {
			voicedNearHops++
		}
	}
	minVoiced := (hops + 1) / 2
	if voicedEchoHops < minVoiced {
		return nil, nil, fmt.Errorf("sparse far-end echo window (%d/%d voiced hops)", voicedEchoHops, hops)
	}
	if voicedNearHops < minVoiced {
		return nil, nil, fmt.Errorf("sparse near-end speech window (%d/%d voiced hops)", voicedNearHops, hops)
	}

	gainRatio := math.Pow(10.0, snrDB/20.0)
	gainRatioSq := gainRatio * gainRatio
	globalScale := (winRmsE * gainRatio) / winRmsN
	mixed := make([]int16, n)
	scaledNear := make([]int16, n)

	var cumEchoSq, cumNearSq float64
	for h := 0; h < hops; h++ {
		start := h * hopSamples
		end := start + hopSamples
		echoHop := farEndEcho[start:end]
		nearHop := nearEndSpeech[start:end]

		var hopEchoSq, hopNearSq float64
		for i := 0; i < hopSamples; i++ {
			ve := float64(echoHop[i])
			vn := float64(nearHop[i])
			hopEchoSq += ve * ve
			hopNearSq += vn * vn
		}
		rmsE := math.Sqrt(hopEchoSq / float64(hopSamples))
		rmsN := math.Sqrt(hopNearSq / float64(hopSamples))
		cumEchoSq += hopEchoSq
		wantCumNearSq := cumEchoSq * gainRatioSq
		wantHopNearSq := wantCumNearSq - cumNearSq

		var scale float64
		switch {
		case rmsN < 50.0:
			// Brief micro-pause in near-end speech: apply natural window scale without amplifying silence floor.
			scale = globalScale
		case wantHopNearSq <= 0:
			// Zero-energy far-end micro-pause hop (or cumulative energy already matched): keep exact prefix SNR.
			scale = 0
		case rmsE < 50.0 && hopEchoSq == 0 && cumNearSq > 0:
			scale = 0
		default:
			scale = math.Sqrt(wantHopNearSq / hopNearSq)
		}

		for i := start; i < end; i++ {
			sn := float64(nearEndSpeech[i]) * scale
			if sn > float64(math.MaxInt16-1) || sn < float64(math.MinInt16+1) {
				return nil, nil, fmt.Errorf("scaled near-end clips int16 at sample %d", i)
			}
			sn16 := clampInt16(sn)
			scaledNear[i] = sn16
			cumNearSq += float64(sn16) * float64(sn16)
			sum := float64(farEndEcho[i]) + float64(sn16)
			if sum > float64(math.MaxInt16-1) || sum < float64(math.MinInt16+1) {
				return nil, nil, fmt.Errorf("mixed pre-AEC signal clips int16 at sample %d", i)
			}
			mixed[i] = clampInt16(sum)
		}
	}
	return mixed, scaledNear, nil
}

// VerifyExercisedMixSNR verifies the exact pre-AEC SNR over the ACTUAL exercised overlap window
// and rejects silent or clipped mixes.
func VerifyExercisedMixSNR(echoWin, scaledNearWin, mixedWin []int16, targetSNRdB, toleranceDB float64) (float64, error) {
	if len(echoWin) == 0 || len(echoWin) != len(scaledNearWin) || len(echoWin) != len(mixedWin) {
		return 0, fmt.Errorf("mismatched or empty exercised window lengths (%d/%d/%d)", len(echoWin), len(scaledNearWin), len(mixedWin))
	}
	rmsE := ComputeRMS(echoWin)
	rmsN := ComputeRMS(scaledNearWin)
	if rmsE < 100.0 {
		return 0, fmt.Errorf("exercised echo window is silent (rms=%.2f)", rmsE)
	}
	if rmsN < 100.0 {
		return 0, fmt.Errorf("exercised near-end window is silent (rms=%.2f)", rmsN)
	}
	clipped := 0
	for _, s := range mixedWin {
		if s >= math.MaxInt16-1 || s <= math.MinInt16+1 {
			clipped++
		}
	}
	if clipped > 0 && float64(clipped)/float64(len(mixedWin)) > 0.001 {
		return 0, fmt.Errorf("exercised mixed window clipped (%d/%d samples)", clipped, len(mixedWin))
	}
	gotSNR := ComputeSNRdB(scaledNearWin, echoWin)
	if math.IsNaN(gotSNR) || math.IsInf(gotSNR, 0) {
		return gotSNR, fmt.Errorf("non-finite exercised SNR: %v", gotSNR)
	}
	if math.Abs(gotSNR-targetSNRdB) > toleranceDB {
		return gotSNR, fmt.Errorf("exercised window SNR %.2f dB outside %.2f +- %.2f dB", gotSNR, targetSNRdB, toleranceDB)
	}
	return gotSNR, nil
}

func normCorr(a, b []int16, step int) float64 {
	var dot, ea, eb float64
	for i := 0; i < len(a); i += step {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		ea += fa * fa
		eb += fb * fb
	}
	if ea < 1e4 || eb < 1e4 {
		return 0
	}
	return math.Abs(dot) / math.Sqrt(ea*eb)
}

func trimLeadingQuiet(samples []int16, maxSkip int) int {
	limit := min(len(samples), maxSkip)
	for i := 0; i < limit; i++ {
		if samples[i] >= 50 || samples[i] <= -50 {
			return i
		}
	}
	return 0
}

func fftRadix2(re, im []float64, inverse bool) {
	n := len(re)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			re[i], re[j] = re[j], re[i]
			im[i], im[j] = im[j], im[i]
		}
	}
	sign := -2.0 * math.Pi
	if inverse {
		sign = 2.0 * math.Pi
	}
	for size := 2; size <= n; size <<= 1 {
		half := size >> 1
		angle := sign / float64(size)
		wStepRe := math.Cos(angle)
		wStepIm := math.Sin(angle)
		for start := 0; start < n; start += size {
			wRe, wIm := 1.0, 0.0
			for k := 0; k < half; k++ {
				u := start + k
				v := u + half
				tRe := wRe*re[v] - wIm*im[v]
				tIm := wRe*im[v] + wIm*re[v]
				re[v] = re[u] - tRe
				im[v] = im[u] - tIm
				re[u] += tRe
				im[u] += tIm
				wRe, wIm = wRe*wStepRe-wIm*wStepIm, wRe*wStepIm+wIm*wStepRe
			}
		}
	}
	if inverse {
		invN := 1.0 / float64(n)
		for i := 0; i < n; i++ {
			re[i] *= invN
			im[i] *= invN
		}
	}
}

func waveformsCorrelatedOneWay(a, b []int16, threshold float64) bool {
	minHops := min(len(a), len(b)) / HopSamples
	if minHops < 4 {
		return false
	}
	// Use a 200 ms (12-hop) multi-syllable correlation window whenever clips allow so two distinct
	// same-locale speakers sharing a brief 66 ms steady vowel never false-trigger, while identical,
	// reused, scaled, shifted, or echo-colored waveforms correlate strongly across all lags.
	winHops := 12
	if minHops-1 < winHops {
		winHops = max(4, minHops-1)
	}
	winLen := HopSamples * winHops
	if len(a) < winLen || len(b) < winLen {
		return false
	}
	startA := max(0, FindActiveVoiceWindow(a, 0, winHops, HopSamples, 150.0, 90.0))
	if skip := trimLeadingQuiet(a[startA:], HopSamples); startA+skip+winLen <= len(a) {
		startA += skip
	}
	if len(a)-startA < winLen {
		return false
	}
	segA := a[startA : startA+winLen]

	var ea float64
	for _, s := range segA {
		f := float64(s)
		ea += f * f
	}
	if ea < 1e4 {
		return false
	}

	startB := max(0, FindActiveVoiceWindow(b, 0, winHops, HopSamples, 150.0, 90.0))
	loB := 0
	hiB := len(b)
	if len(b) > SampleRateHz*8 {
		loB = max(0, startB-SampleRateHz*2)
		hiB = min(len(b), startB+SampleRateHz*6)
		if hiB-loB < winLen {
			loB = 0
			hiB = min(len(b), SampleRateHz*8)
		}
	}
	segB := b[loB:hiB]
	if len(segB) < winLen {
		return false
	}
	maxLag := len(segB) - winLen

	// Fast exact-alignment check for direct/unshifted/same-window matches before full lag sweep.
	for _, probeLag := range []int{0, startA - loB, startB - loB} {
		if probeLag >= 0 && probeLag <= maxLag && normCorr(segA, segB[probeLag:probeLag+winLen], 1) >= threshold {
			return true
		}
	}

	// Exact stride-1 overlap-save FFT cross-correlation across EVERY lag residue (0..maxLag)
	// so no sample offset (odd/even/padded/shifted) can ever be missed.
	prefB := make([]float64, len(segB)+1)
	for i, s := range segB {
		f := float64(s)
		prefB[i+1] = prefB[i] + f*f
	}

	fftN := 16384
	for fftN < winLen*2 {
		fftN <<= 1
	}
	if len(segB) < fftN {
		n := 1
		for n < len(segB) {
			n <<= 1
		}
		if n >= winLen {
			fftN = n
		}
	}
	blockStep := fftN - winLen + 1

	aRe := make([]float64, fftN)
	aIm := make([]float64, fftN)
	for i, s := range segA {
		aRe[i] = float64(s)
	}
	fftRadix2(aRe, aIm, false)

	bRe := make([]float64, fftN)
	bIm := make([]float64, fftN)
	for blockStart := 0; blockStart <= maxLag; blockStart += blockStep {
		clear(bRe)
		clear(bIm)
		blockEnd := min(len(segB), blockStart+fftN)
		for i := blockStart; i < blockEnd; i++ {
			bRe[i-blockStart] = float64(segB[i])
		}
		fftRadix2(bRe, bIm, false)
		for i := 0; i < fftN; i++ {
			re := aRe[i]*bRe[i] + aIm[i]*bIm[i]
			im := aRe[i]*bIm[i] - aIm[i]*bRe[i]
			bRe[i], bIm[i] = re, im
		}
		fftRadix2(bRe, bIm, true)
		limit := min(blockStep, maxLag-blockStart+1)
		for k := 0; k < limit; k++ {
			lag := blockStart + k
			eb := prefB[lag+winLen] - prefB[lag]
			if eb < 1e4 {
				continue
			}
			if math.Abs(bRe[k])/math.Sqrt(ea*eb) >= threshold-1e-6 {
				if normCorr(segA, segB[lag:lag+winLen], 1) >= threshold {
					return true
				}
			}
		}
	}
	return false
}

// WaveformsCorrelated reports whether a and b share correlated active voiced speech at any
// positive or negative lag with normalized cross-correlation >= threshold (symmetric and
// invariant to leading silence, padding, offset, and scaling).
func WaveformsCorrelated(a, b []int16, threshold float64) bool {
	if len(a) < HopSamples*4 || len(b) < HopSamples*4 {
		return false
	}
	return waveformsCorrelatedOneWay(a, b, threshold) || waveformsCorrelatedOneWay(b, a, threshold)
}

// IsSustainedVoicedHop reports whether a playback hop carries genuine sustained voiced energy
// (rejecting isolated impulse spikes in otherwise silent audio).
func IsSustainedVoicedHop(hop []int16) bool {
	if len(hop) < HopSamples/2 || ComputeRMS(hop) < 150.0 {
		return false
	}
	active := 0
	zeroCrossings := 0
	for i, s := range hop {
		if s >= 50 || s <= -50 {
			active++
		}
		if i > 0 && ((hop[i-1] >= 0 && s < 0) || (hop[i-1] < 0 && s >= 0)) {
			zeroCrossings++
		}
	}
	return active*2 >= len(hop) && zeroCrossings >= 2
}

// LocalPlaybackSink models a real paced audio output sink playing current-cue PCM16 frames
// hop-by-hop and halting immediately with observed cessation timestamps on barge-in.
type LocalPlaybackSink struct {
	mu              sync.Mutex
	queue           []int16
	playing         bool
	stopped         bool
	wasActiveOnStop bool
	voicedPlayed    bool
	voicedHopsRun   int
	stopReqCh       chan struct{}
	stoppedCh       chan time.Time
	voicedPlayedCh  chan struct{}
	voicedOnce      sync.Once
	stepCh          chan chan struct{}
	hopInterval     time.Duration
	startedOnce     sync.Once
	stopOnce        sync.Once
}

// NewLocalPlaybackSink creates a paced local audio playback sink.
func NewLocalPlaybackSink(hopInterval time.Duration) *LocalPlaybackSink {
	if hopInterval <= 0 {
		hopInterval = DefaultHopDuration
	}
	return &LocalPlaybackSink{
		stopReqCh:      make(chan struct{}),
		stoppedCh:      make(chan time.Time, 1),
		voicedPlayedCh: make(chan struct{}),
		hopInterval:    hopInterval,
	}
}

// NewLockstepPlaybackSink creates a local audio playback sink whose hop consumption is advanced
// explicitly in lockstep with an external hop loop via StepHop(), preventing independent ticker
// drift while never fabricating or re-enqueueing audio when the queue runs out.
func NewLockstepPlaybackSink() *LocalPlaybackSink {
	return &LocalPlaybackSink{
		stopReqCh:      make(chan struct{}),
		stoppedCh:      make(chan time.Time, 1),
		voicedPlayedCh: make(chan struct{}),
		stepCh:         make(chan chan struct{}),
	}
}

// Enqueue appends current-cue PCM16 samples to the active local playback buffer.
func (p *LocalPlaybackSink) Enqueue(samples []int16) {
	if len(samples) == 0 {
		return
	}
	p.mu.Lock()
	if !p.stopped {
		p.queue = append(p.queue, samples...)
	}
	p.mu.Unlock()
}

// Start begins paced playback of queued samples in a background goroutine.
func (p *LocalPlaybackSink) Start() {
	p.startedOnce.Do(func() {
		p.mu.Lock()
		p.playing = true
		p.mu.Unlock()
		go p.run()
	})
}

// StepHop advances a lockstep playback sink by exactly one HopSamples playout tick and waits for
// that hop to finish consuming (or for Stop() to halt the sink).
func (p *LocalPlaybackSink) StepHop() {
	if p.stepCh == nil {
		return
	}
	p.Start()
	select {
	case <-p.stopReqCh:
		return
	default:
	}
	done := make(chan struct{})
	select {
	case <-p.stopReqCh:
		return
	case p.stepCh <- done:
	}
	select {
	case <-done:
	case <-p.stopReqCh:
	}
}

func (p *LocalPlaybackSink) consumeHop() {
	p.mu.Lock()
	if len(p.queue) >= HopSamples {
		hop := p.queue[:HopSamples]
		p.queue = p.queue[HopSamples:]
		if IsSustainedVoicedHop(hop) {
			p.voicedHopsRun++
			if p.voicedHopsRun >= 3 {
				p.voicedPlayed = true
				p.voicedOnce.Do(func() { close(p.voicedPlayedCh) })
			}
		} else {
			p.voicedHopsRun = 0
		}
	} else {
		// Empty or partial-hop underrun tick: clear partial tail and reset consecutive voiced streak.
		p.queue = nil
		p.voicedHopsRun = 0
	}
	p.mu.Unlock()
}

func (p *LocalPlaybackSink) finishStop() {
	p.mu.Lock()
	p.wasActiveOnStop = p.playing && len(p.queue) > 0
	p.playing = false
	p.stopped = true
	p.queue = nil // flush unplayed audio on barge-in cessation
	p.mu.Unlock()
	p.stoppedCh <- time.Now()
}

func (p *LocalPlaybackSink) run() {
	if p.stepCh != nil {
		for {
			select {
			case <-p.stopReqCh:
				p.finishStop()
				return
			case done := <-p.stepCh:
				p.consumeHop()
				close(done)
			}
		}
	}
	ticker := time.NewTicker(p.hopInterval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopReqCh:
			p.finishStop()
			return
		case <-ticker.C:
			p.consumeHop()
		}
	}
}

// PlayedVoiced reports whether the sink actually played out at least one voiced hop on a playback tick.
func (p *LocalPlaybackSink) PlayedVoiced() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.voicedPlayed
}

// VoicedPlayedCh is closed once the sink plays out its first voiced hop.
func (p *LocalPlaybackSink) VoicedPlayedCh() <-chan struct{} {
	return p.voicedPlayedCh
}

// Stop halts local playback, flushes any buffered audio, and blocks until playback has
// actually ceased, returning the observed cessation timestamp.
func (p *LocalPlaybackSink) Stop() time.Time {
	var ceased time.Time
	p.stopOnce.Do(func() {
		p.Start() // ensure goroutine exists if Stop called early
		close(p.stopReqCh)
		ceased = <-p.stoppedCh
	})
	if ceased.IsZero() {
		ceased = time.Now()
	}
	return ceased
}

// WasActiveOnStop reports whether the sink was actively playing queued audio when Stop() halted it.
func (p *LocalPlaybackSink) WasActiveOnStop() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.wasActiveOnStop
}

// BufferedSamples returns how many unplayed samples remain queued for output.
func (p *LocalPlaybackSink) BufferedSamples() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queue)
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

// EchoCancellerVAD implements a delay-aware NLMS acoustic echo canceller + near-end
// double-talk VAD operating on 400-sample (16.67 ms @ 24 kHz) microphone hops.
type EchoCancellerVAD struct {
	taps               int
	weights            []float64
	refHist            []float64 // refHist[k] = ref[t-1-k]
	mu                 float64
	onsetHops          int
	activeRun          int
	bargeInActive      bool
	residualFloor      float64
	erleRatioThresh    float64
	doubleTalkMicRatio float64
	delayLocked        bool
	lockedLag          int
	converged          bool
	winStart           int
	winEnd             int
}

// NewEchoCancellerVAD constructs a delay-aware NLMS echo canceller + double-talk detector.
// Filter span covers up to ~12 ms (288 taps @ 24 kHz) of acoustic speaker-to-mic delay.
func NewEchoCancellerVAD() *EchoCancellerVAD {
	const taps = 288
	return &EchoCancellerVAD{
		taps:               taps,
		weights:            make([]float64, taps),
		refHist:            make([]float64, taps),
		mu:                 0.55,
		onsetHops:          3, // 3 * 16.67 ms = 50 ms onset confirmation
		residualFloor:      140.0,
		erleRatioThresh:    0.35, // resRMS / yHatRMS threshold (-3 dB double-talk gives ~0.71, echo-only < 0.08)
		doubleTalkMicRatio: 0.32, // resRMS / micRMS threshold (-3 dB double-talk gives ~0.58, echo-only < 0.08)
		winStart:           0,
		winEnd:             taps,
	}
}

type hopDetector interface {
	Reset() error
	PrimeReference([]int16) error
	Step([]int16, []int16) (HopDecision, error)
	Close() error
}

func (a *EchoCancellerVAD) Reset() error {
	clear(a.weights)
	clear(a.refHist)
	a.activeRun, a.bargeInActive, a.delayLocked, a.lockedLag, a.converged = 0, false, false, 0, false
	a.winStart, a.winEnd = 0, a.taps
	return nil
}
func (a *EchoCancellerVAD) Step(mic, ref []int16) (HopDecision, error) {
	return a.ProcessHop(mic, ref), nil
}
func (a *EchoCancellerVAD) Close() error { return nil }

type goHopDetector struct{ *EchoCancellerVAD }

func (g goHopDetector) PrimeReference(p []int16) error {
	g.EchoCancellerVAD.PrimeReference(p)
	return nil
}

const webEchoBridgeScript = `import { pathToFileURL } from "node:url";
import readline from "node:readline";
const mod = await import(pathToFileURL(process.argv[1]).href);
let g = mod.speakerGuard(), dt = mod.doubleTalkDetector(), n = 0;
const dec = (s) => { const b = Buffer.from(s, "base64"); return new Int16Array(b.buffer, b.byteOffset, b.byteLength >> 1); };
for await (const line of readline.createInterface({ input: process.stdin, crlfDelay: Infinity })) {
  if (!line) continue;
  const r = JSON.parse(line);
  if (r.op === "reset") { g = mod.speakerGuard(); dt = mod.doubleTalkDetector(); n = 0; process.stdout.write('{"ok":true}\n'); }
  else if (r.op === "prime") { const ref = dec(r.ref), z = new Int16Array(400); for (let i = 0; i + 400 <= ref.length; i += 400) g(z, ref.subarray(i, i + 400)); process.stdout.write('{"ok":true}\n'); }
  else if (r.op === "step") {
    const res = Int16Array.from(dec(r.mic)), ref = dec(r.ref);
    const d = dt.step({ residual: res, rendered: ref, estimate: g(res, ref), playbackActive: true, nowMs: (n++) * (1000 / 60) });
    process.stdout.write(JSON.stringify({ bargeIn: !!d.bargeIn, suppressed: !!d.suppressed, residual: Buffer.from(res.buffer, res.byteOffset, res.byteLength).toString("base64") }) + "\n");
  }
}`

type webEchoDetector struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *bufio.Scanner
	latched bool
}

func newWebEchoDetector(modulePath string) (*webEchoDetector, error) {
	absPath, err := filepath.Abs(modulePath)
	if err != nil {
		return nil, fmt.Errorf("web_echo_module_path:%w", err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, fmt.Errorf("web_echo_module_missing")
	}
	var cmd *exec.Cmd
	if bin, err := exec.LookPath("node"); err == nil {
		cmd = exec.Command(bin, "--experimental-strip-types", "-e", webEchoBridgeScript, absPath)
	} else if bin, err := exec.LookPath("bun"); err == nil {
		cmd = exec.Command(bin, "-e", webEchoBridgeScript, absPath)
	} else {
		return nil, fmt.Errorf("web_echo_runtime_missing:need_node_or_bun")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("web_echo_start:%w", err)
	}
	sc := bufio.NewScanner(stdoutPipe)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	d := &webEchoDetector{cmd: cmd, stdin: stdin, stdout: sc}
	if err := d.Reset(); err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("web_echo_init:%w", err)
	}
	return d, nil
}

func (w *webEchoDetector) call(req map[string]any, resp any) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err := w.stdin.Write(append(b, '\n')); err != nil {
		return err
	}
	if !w.stdout.Scan() {
		if w.stdout.Err() != nil {
			return w.stdout.Err()
		}
		return io.EOF
	}
	return json.Unmarshal(w.stdout.Bytes(), resp)
}

func (w *webEchoDetector) Reset() error {
	w.latched = false
	return w.call(map[string]any{"op": "reset"}, &struct{}{})
}

func (w *webEchoDetector) PrimeReference(priorRef []int16) error {
	if len(priorRef) > 12000 {
		priorRef = priorRef[len(priorRef)-12000:]
	}
	aligned := (len(priorRef) / HopSamples) * HopSamples
	if aligned == 0 {
		return nil
	}
	return w.call(map[string]any{"op": "prime", "ref": base64.StdEncoding.EncodeToString(EncodePCM16LE(priorRef[len(priorRef)-aligned:]))}, &struct{}{})
}

func (w *webEchoDetector) Step(mic, ref []int16) (HopDecision, error) {
	var resp struct {
		BargeIn    bool   `json:"bargeIn"`
		Suppressed bool   `json:"suppressed"`
		Residual   string `json:"residual"`
	}
	if err := w.call(map[string]any{"op": "step", "mic": base64.StdEncoding.EncodeToString(EncodePCM16LE(mic)), "ref": base64.StdEncoding.EncodeToString(EncodePCM16LE(ref))}, &resp); err != nil {
		return HopDecision{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Residual)
	if err != nil {
		return HopDecision{}, err
	}
	res := DecodePCM16LE(raw)
	w.latched = w.latched || resp.BargeIn
	return HopDecision{Residual: res, ResidualRMS: ComputeRMS(res), FarEndRMS: ComputeRMS(ref), Suppressed: resp.Suppressed, BargeInDetected: w.latched, DoubleTalk: !resp.Suppressed}, nil
}

func (w *webEchoDetector) Close() error {
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Wait()
	}
	return nil
}

// PrimeReference pre-populates the far-end reference delay line with samples played immediately
// prior to the first ProcessHop call (e.g. when starting at an active voice offset in a TTS clip).
func (a *EchoCancellerVAD) PrimeReference(priorRef []int16) {
	if len(priorRef) == 0 {
		return
	}
	m := len(priorRef)
	limit := a.taps
	if m < limit {
		limit = m
	}
	for k := 0; k < limit; k++ {
		a.refHist[k] = float64(priorRef[m-1-k])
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
// uncorrelated near-end human speech (double-talk barge-in) while suppressing pure echo
// across realistic speech waveforms (including leading silences, pauses, vowels, plosives, and fricatives).
func (a *EchoCancellerVAD) ProcessHop(micFrame, farEndRef []int16) HopDecision {
	n := len(micFrame)
	residual := make([]int16, n)
	if n == 0 {
		return HopDecision{Residual: residual}
	}

	// Build contiguous reference buffer: refBuf[a.taps+i-k] == ref[t+i-k].
	refBuf := make([]float64, a.taps+n)
	for k := 0; k < a.taps; k++ {
		refBuf[a.taps-1-k] = a.refHist[k]
	}
	var refHopSq, micSq float64
	for i := 0; i < n; i++ {
		var r float64
		if i < len(farEndRef) {
			r = float64(farEndRef[i])
		}
		refBuf[a.taps+i] = r
		refHopSq += r * r
		m := float64(micFrame[i])
		micSq += m * m
	}
	farRMS := math.Sqrt(refHopSq / float64(n))
	micRMS := math.Sqrt(micSq / float64(n))

	var refWinSq float64
	for _, r := range refBuf {
		refWinSq += r * r
	}
	refWinRMS := math.Sqrt(refWinSq / float64(len(refBuf)))

	// Estimate speaker-to-mic propagation delay via normalized cross-correlation before locking
	// a focused 64-tap adaptive window around the echo path (4.5x faster convergence on colored speech).
	lagScanned := false
	bestLag := a.lockedLag
	bestCorr := 0.0
	if !a.delayLocked && micRMS > 80.0 && refWinRMS > 100.0 {
		lagScanned = true
		bestLag = -1
		for d := 0; d < a.taps; d++ {
			var dot, refE float64
			base := a.taps - d
			for i := 0; i < n; i++ {
				r := refBuf[base+i]
				dot += float64(micFrame[i]) * r
				refE += r * r
			}
			if refE > 1e4 && micSq > 1e4 {
				c := math.Abs(dot) / math.Sqrt(micSq*refE)
				if c > bestCorr {
					bestCorr = c
					bestLag = d
				}
			}
		}
		if bestLag >= 0 && bestCorr >= 0.80 {
			ws := bestLag - 8
			if ws < 0 {
				ws = 0
			}
			we := ws + 64
			if we > a.taps {
				we = a.taps
				ws = we - 64
				if ws < 0 {
					ws = 0
				}
			}
			a.winStart = ws
			a.winEnd = we
			a.lockedLag = bestLag
			a.delayLocked = true
		}
	} else if a.delayLocked && !a.converged && micRMS > 80.0 && refWinRMS > 100.0 {
		// Check correlation at locked lag while still converging.
		lagScanned = true
		var dot, refE float64
		base := a.taps - a.lockedLag
		for i := 0; i < n; i++ {
			r := refBuf[base+i]
			dot += float64(micFrame[i]) * r
			refE += r * r
		}
		if refE > 1e4 && micSq > 1e4 {
			bestCorr = math.Abs(dot) / math.Sqrt(micSq*refE)
		}
	}

	// Pass 1: evaluate current NLMS echo prediction error before deciding whether to adapt
	// (freeze adaptation during strong double-talk so near-end speech never corrupts echo weights).
	ws, we := a.winStart, a.winEnd
	preErr := make([]float64, n)
	var preResSq, yHatSq float64
	for i := 0; i < n; i++ {
		var yHat float64
		base := a.taps + i
		for k := ws; k < we; k++ {
			yHat += a.weights[k] * refBuf[base-k]
		}
		e := float64(micFrame[i]) - yHat
		preErr[i] = e
		preResSq += e * e
		yHatSq += yHat * yHat
	}
	preResRMS := math.Sqrt(preResSq / float64(n))
	yHatRMS := math.Sqrt(yHatSq / float64(n))

	// Far-end is active if either the current hop, the 12 ms delay line, or predicted echo has energy.
	farActive := farRMS > 100.0 || refWinRMS > 100.0 || yHatRMS > 100.0

	strongDoubleTalk := false
	if a.converged && farActive {
		if preResRMS > a.residualFloor &&
			micRMS > 1.0 && (preResRMS/micRMS) > a.doubleTalkMicRatio &&
			(yHatRMS < 100.0 || (preResRMS/yHatRMS) > a.erleRatioThresh) {
			strongDoubleTalk = true
		}
	} else if !a.converged && lagScanned && farActive && micRMS > a.residualFloor && bestCorr < 0.72 {
		strongDoubleTalk = true
	}

	// Pass 2: adapt NLMS weights (when not in double-talk) and emit residual.
	var resRMS float64
	if !strongDoubleTalk {
		passes := 1
		if !a.converged && a.delayLocked && farActive && micRMS > 80.0 {
			// Two cold-start sweeps on the focused window lock onto colored real speech in 1-2 hops.
			passes = 2
		}
		var resSq, postYHatSq float64
		for p := 0; p < passes; p++ {
			resSq = 0
			postYHatSq = 0
			for i := 0; i < n; i++ {
				var yHat, norm float64
				base := a.taps + i
				for k := ws; k < we; k++ {
					rk := refBuf[base-k]
					yHat += a.weights[k] * rk
					norm += rk * rk
				}
				e := float64(micFrame[i]) - yHat
				if norm > 1e4 {
					step := a.mu * e / (norm + 1e5)
					for k := ws; k < we; k++ {
						a.weights[k] += step * refBuf[base-k]
					}
				}
				if p == passes-1 {
					residual[i] = clampInt16(e)
					resSq += e * e
					postYHatSq += yHat * yHat
				}
			}
		}
		resRMS = math.Sqrt(resSq / float64(n))
		postYHatRMS := math.Sqrt(postYHatSq / float64(n))
		if postYHatRMS > yHatRMS {
			yHatRMS = postYHatRMS
		}
		if !a.converged && a.delayLocked && farActive && micRMS > 150.0 && yHatRMS > 100.0 && (resRMS/micRMS) < 0.25 {
			a.converged = true
		}
	} else {
		for i := 0; i < n; i++ {
			residual[i] = clampInt16(preErr[i])
		}
		resRMS = preResRMS
	}

	// Update reference history to the end of this hop for the next ProcessHop call.
	for k := 0; k < a.taps; k++ {
		a.refHist[k] = refBuf[a.taps+n-1-k]
	}

	// Double-talk / near-end voice onset decision:
	// - When far-end is active & converged: require residual above absolute floor, mic ratio, and echo ratio.
	// - When far-end is active & converging: trigger only on strongly uncorrelated near-end speech.
	// - When far-end (and its 12 ms delay tail) is silent: standard energy threshold.
	var hopVoiced bool
	if farActive {
		if a.converged {
			hopVoiced = resRMS > a.residualFloor &&
				micRMS > 1.0 && (resRMS/micRMS) > a.doubleTalkMicRatio &&
				(yHatRMS < 100.0 || (resRMS/yHatRMS) > a.erleRatioThresh)
		} else {
			hopVoiced = lagScanned && micRMS > a.residualFloor && resRMS > a.residualFloor && bestCorr < 0.72
		}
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
// empty/silent audio, digital clipping (>5% full-scale), DC offset, abnormal zero-crossing/spectral
// rate or pitch corruption, chunk-boundary zero dropouts, or an abrupt untapered mid-word cutoff
// at the tail (evaluated over both the final 1 ms energy window and terminal sample).
func DetectMidWordClip(samples []int16, sampleRate int) (bool, string) {
	if len(samples) == 0 {
		return true, "empty_pcm_buffer"
	}
	if sampleRate <= 0 {
		return true, "invalid_sample_rate"
	}
	minSamples := (sampleRate * MinAnalyzableSpeechMs) / 1000
	if len(samples) < minSamples {
		return true, "insufficient_analyzable_speech_duration"
	}
	rms := ComputeRMS(samples)
	if rms < 50.0 {
		return true, "silent_pcm_buffer"
	}
	// Require >= 80 ms of genuinely voiced 1 ms frames AND >= 70 ms of actual active samples
	// (|s| >= 50) within those frames so quarter-active blocks padded with zeros cannot spoof duration.
	if msLen := sampleRate / 1000; msLen >= 8 {
		voicedMs := 0
		voicedActiveSamples := 0
		for off := 0; off+msLen <= len(samples); off += msLen {
			sub := samples[off : off+msLen]
			active := 0
			for _, s := range sub {
				if s >= 50 || s <= -50 {
					active++
				}
			}
			if active*2 >= msLen && ComputeRMS(sub) >= 100.0 {
				voicedMs++
				voicedActiveSamples += active
			}
		}
		minActiveSamples := (sampleRate * 70) / 1000
		if voicedMs < 80 || voicedActiveSamples < minActiveSamples {
			return true, "insufficient_voiced_speech_duration"
		}
	}

	// Check for sustained full-scale digital clipping (>5%) and DC offset / stuck signal.
	clipped := 0
	var meanSum float64
	zeroCrossings := 0
	for i, s := range samples {
		if s >= math.MaxInt16-1 || s <= math.MinInt16+1 {
			clipped++
		}
		meanSum += float64(s)
		if i > 0 && ((samples[i-1] >= 0 && s < 0) || (samples[i-1] < 0 && s >= 0)) {
			zeroCrossings++
		}
	}
	if float64(clipped)/float64(len(samples)) > 0.05 {
		return true, "excessive_digital_clipping"
	}
	mean := meanSum / float64(len(samples))
	if math.Abs(mean) > rms*0.50 {
		return true, "excessive_dc_offset"
	}
	if zeroCrossings == 0 {
		return true, "zero_crossings_absent"
	}

	// Calibrated short-time ZCR & autocorrelation pitch/spectral continuity check on 20 ms voiced frames.
	frameLen := sampleRate / 50 // 480 samples @ 24 kHz
	if frameLen >= 160 && len(samples) >= frameLen {
		voicedFrames := 0
		zcrSum := 0.0
		highZCRFrames := 0
		pitchPeriods := make([]float64, 0, len(samples)/frameLen)
		minLag := sampleRate / 600 // 600 Hz upper pitch bound
		maxLag := sampleRate / 60  // 60 Hz lower pitch bound
		if maxLag >= frameLen-1 {
			maxLag = frameLen / 2
		}
		for off := 0; off+frameLen <= len(samples); off += frameLen {
			fr := samples[off : off+frameLen]
			frRMS := ComputeRMS(fr)
			if frRMS < rms*0.30 || frRMS < 100.0 {
				continue
			}
			voicedFrames++
			zc := 0
			for i := 1; i < len(fr); i++ {
				if (fr[i-1] >= 0 && fr[i] < 0) || (fr[i-1] < 0 && fr[i] >= 0) {
					zc++
				}
			}
			zcr := float64(zc) / float64(len(fr))
			zcrSum += zcr
			if zcr > 0.45 {
				highZCRFrames++
			}
			// Normalized autocorrelation for voiced fundamental pitch continuity.
			if maxLag > minLag {
				var e0 float64
				for _, v := range fr {
					fv := float64(v)
					e0 += fv * fv
				}
				if e0 > 0 {
					bestR := 0.0
					bestLag := 0
					for lag := minLag; lag <= maxLag; lag++ {
						var num, e1, e2 float64
						lim := len(fr) - lag
						for i := 0; i < lim; i++ {
							a := float64(fr[i])
							b := float64(fr[i+lag])
							num += a * b
							e1 += a * a
							e2 += b * b
						}
						if e1 > 0 && e2 > 0 {
							r := num / math.Sqrt(e1*e2)
							if r > bestR {
								bestR = r
								bestLag = lag
							}
						}
					}
					if bestR >= 0.70 && bestLag > 0 {
						pitchPeriods = append(pitchPeriods, float64(sampleRate)/float64(bestLag))
					}
				}
			}
		}
		if voicedFrames > 0 {
			meanZCR := zcrSum / float64(voicedFrames)
			if meanZCR > 0.42 || float64(highZCRFrames)/float64(voicedFrames) > 0.50 {
				return true, "spectral_zcr_corruption"
			}
			if meanZCR < 0.002 {
				return true, "spectral_subaudible_rumble"
			}
		}
		// Detect gross pitch-shift / clock-rate corruption if pitch jumps violently (>2.8x) on >50% of transitions.
		if len(pitchPeriods) >= 4 {
			violentJumps := 0
			for i := 1; i < len(pitchPeriods); i++ {
				hi := math.Max(pitchPeriods[i], pitchPeriods[i-1])
				lo := math.Min(pitchPeriods[i], pitchPeriods[i-1])
				if lo > 0 && hi/lo > 2.8 {
					violentJumps++
				}
			}
			if float64(violentJumps)/float64(len(pitchPeriods)-1) > 0.50 {
				return true, "pitch_continuity_glitch"
			}
		}
	}

	// Check for internal 100 ms chunk-boundary dropouts (abrupt zero gap >= 10 ms bordered by high energy).
	if len(samples) >= OutputChunkSamples+240 {
		for b := OutputChunkSamples; b+240 < len(samples); b += OutputChunkSamples {
			allZero := true
			for i := b; i < b+240; i++ {
				if samples[i] != 0 {
					allZero = false
					break
				}
			}
			if allZero && math.Abs(float64(samples[b-1])) > 6000 {
				return true, "chunk_boundary_dropout"
			}
		}
	}

	// Check tail edge: studio.rs applies a 6 ms cosine taper or natural speech decays toward 0.
	// Evaluate BOTH the terminal sample AND the final 3 ms window (long enough to span pitch
	// zero-crossings) so an abrupt mid-word cut cannot hide by landing near a zero crossing.
	last := math.Abs(float64(samples[len(samples)-1]))
	if len(samples) >= 48 && last > 12000 && last > rms*2.0 {
		return true, "abrupt_untapered_tail_spike"
	}
	tail3ms := (sampleRate * 3) / 1000
	if tail3ms < 48 {
		tail3ms = 48
	}
	if len(samples) >= sampleRate/20 && len(samples) > tail3ms {
		tail := samples[len(samples)-tail3ms:]
		tailRMS := ComputeRMS(tail)
		var tailPeak float64
		for _, s := range tail {
			if v := math.Abs(float64(s)); v > tailPeak {
				tailPeak = v
			}
		}
		if tailRMS > rms*0.25 && tailPeak > 1500 {
			return true, "abrupt_mid_word_tail_cutoff"
		}
	}
	return false, ""
}
