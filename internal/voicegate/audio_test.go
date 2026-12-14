package voicegate

import (
	"math"
	"testing"
)

func TestSynthesizeSpeechLikePCMDeterministic(t *testing.T) {
	a := SynthesizeSpeechLikePCM(42, "pt-BR", 300, SampleRateHz)
	b := SynthesizeSpeechLikePCM(42, "pt-BR", 300, SampleRateHz)
	c := SynthesizeSpeechLikePCM(43, "en", 300, SampleRateHz)

	if len(a) != 7200 {
		t.Fatalf("expected 7200 samples for 300ms@24kHz, got %d", len(a))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("non-deterministic sample at %d: %d != %d", i, a[i], b[i])
		}
	}
	diff := 0
	for i := range a {
		if a[i] != c[i] {
			diff++
		}
	}
	if diff == 0 {
		t.Fatal("different seed/locale produced identical waveform")
	}
}

func TestMixAtSNRAccuracy(t *testing.T) {
	farEnd := SynthesizeSpeechLikePCM(101, "pt-BR", 500, SampleRateHz)
	echo := SimulateEchoPath(farEnd, 72, 0.45)
	near := SynthesizeSpeechLikePCM(202, "en", 500, SampleRateHz)

	for _, targetSNR := range []float64{-3, 0, 6} {
		mixed := MixAtSNR(echo, near, targetSNR)
		if len(mixed) != len(echo) {
			t.Fatalf("snr %v: length mismatch", targetSNR)
		}
		// Extract near component from mixed - echo (valid since no clipping occurs here).
		extractedNear := make([]int16, len(mixed))
		for i := range mixed {
			extractedNear[i] = mixed[i] - echo[i]
		}
		gotSNR := ComputeSNRdB(extractedNear, echo)
		if math.Abs(gotSNR-targetSNR) > 0.25 {
			t.Fatalf("target SNR %.1f dB: got %.2f dB", targetSNR, gotSNR)
		}
	}
}

func TestEchoCancellerVADZeroSelfEchoAndHighBargeInDetection(t *testing.T) {
	farEnd := SynthesizeSpeechLikePCM(777, "pt-BR", 1200, SampleRateHz)

	// 20/20 echo-only control trials MUST produce 0 false triggers.
	falseTriggers := 0
	for trial := 0; trial < 20; trial++ {
		delay := 48 + (trial%5)*24
		gain := 0.35 + float64(trial%4)*0.08
		echo := SimulateEchoPath(farEnd, delay, gain)
		aec := NewEchoCancellerVAD()
		for h := 0; h < 35; h++ {
			s := h * HopSamples
			e := s + HopSamples
			dec := aec.ProcessHop(echo[s:e], farEnd[s:e])
			if dec.BargeInDetected {
				falseTriggers++
				break
			}
		}
	}
	if falseTriggers != 0 {
		t.Fatalf("expected 0/20 self-echo false triggers, got %d/20", falseTriggers)
	}

	// Near-end interrupts across {-3, 0, +6} dB × {pt-BR, en} MUST detect >=19/20 in < 300ms.
	for _, locale := range []string{"pt-BR", "en"} {
		for _, snr := range []float64{-3, 0, 6} {
			detectedUnder300 := 0
			for trial := 0; trial < 20; trial++ {
				delay := 48 + (trial%4)*24
				echo := SimulateEchoPath(farEnd, delay, 0.40)
				near := SynthesizeSpeechLikePCM(uint64(5000+trial*19+int(snr)*11), locale, 500, SampleRateHz)

				converge := 6 * HopSamples
				mixed := make([]int16, len(echo))
				copy(mixed[:converge], echo[:converge])
				winEnd := minInt(converge+len(near), len(echo))
				seg := MixAtSNR(echo[converge:winEnd], near[:winEnd-converge], snr)
				copy(mixed[converge:winEnd], seg)

				aec := NewEchoCancellerVAD()
				for h := 0; h < 30; h++ {
					s := h * HopSamples
					e := s + HopSamples
					dec := aec.ProcessHop(mixed[s:e], farEnd[s:e])
					if dec.BargeInDetected {
						detectDelayMs := float64((h-6)*HopSamples) * 1000.0 / float64(SampleRateHz)
						if h >= 6 && detectDelayMs < 300.0 {
							detectedUnder300++
						}
						break
					}
				}
			}
			if detectedUnder300 < 19 {
				t.Fatalf("locale=%s snr=%.0fdB: expected >=19/20 detected under 300ms, got %d/20",
					locale, snr, detectedUnder300)
			}
		}
	}
}

func TestPCM16RoundTripAndMidWordClipDetection(t *testing.T) {
	pcm := SynthesizeSpeechLikePCM(9, "pt-BR", 250, SampleRateHz)
	raw := EncodePCM16LE(pcm)
	decoded := DecodePCM16LE(raw)
	if len(decoded) != len(pcm) {
		t.Fatalf("round-trip len mismatch: %d != %d", len(decoded), len(pcm))
	}
	for i := range pcm {
		if decoded[i] != pcm[i] {
			t.Fatalf("sample %d mismatch: %d != %d", i, decoded[i], pcm[i])
		}
	}

	if clipped, reason := DetectMidWordClip(pcm, SampleRateHz); clipped {
		t.Fatalf("clean tapered speech flagged as clipped: %s", reason)
	}
	if clipped, _ := DetectMidWordClip(make([]int16, 400), SampleRateHz); !clipped {
		t.Fatal("all-zero silent buffer should fail DetectMidWordClip")
	}
	abrupt := append([]int16(nil), pcm...)
	abrupt[len(abrupt)-1] = 28000
	if clipped, _ := DetectMidWordClip(abrupt, SampleRateHz); !clipped {
		t.Fatal("abrupt untapered tail spike should fail DetectMidWordClip")
	}
}
