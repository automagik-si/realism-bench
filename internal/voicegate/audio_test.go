package voicegate

import (
	"math"
	"testing"
	"time"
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

func TestMixAtSNRAccuracyAndExercisedWindowVerification(t *testing.T) {
	farEnd := SynthesizeSpeechLikePCM(1234, "pt-BR", 800, SampleRateHz)
	echo := SimulateEchoPath(farEnd, 48, 0.28)
	near := SynthesizeSpeechLikePCM(1000, "pt-BR", 600, SampleRateHz)

	startE := FindActiveVoiceOffset(echo, 16, HopSamples, 180.0)
	startN := FindActiveVoiceOffset(near, 10, HopSamples, 180.0)
	if startE < 0 || startN < 0 {
		t.Fatalf("failed locating active voiced regions: startE=%d startN=%d", startE, startN)
	}
	overlapE := echo[startE+6*HopSamples : startE+16*HopSamples]
	overlapN := near[startN : startN+10*HopSamples]

	for _, targetSNR := range []float64{-3, 0, 6} {
		mixed, scaledNear, err := MixAtSNRExact(overlapE, overlapN, targetSNR, HopSamples)
		if err != nil {
			t.Fatalf("MixAtSNRExact(%.0fdB) failed: %v", targetSNR, err)
		}
		// Verify EVERY exercised prefix (1..10 hops) stays strictly within +-0.5 dB!
		for hops := 1; hops <= 10; hops++ {
			n := hops * HopSamples
			gotSNR, err := VerifyExercisedMixSNR(overlapE[:n], scaledNear[:n], mixed[:n], targetSNR, 0.5)
			if err != nil {
				t.Fatalf("target %.0fdB prefix %d hops failed: %v (got=%.2fdB)", targetSNR, hops, err, gotSNR)
			}
			if math.Abs(gotSNR-targetSNR) > 0.5 {
				t.Fatalf("target %.0fdB prefix %d hops out of tolerance: got %.2fdB", targetSNR, hops, gotSNR)
			}
		}
	}

	// Reject silent mixes.
	silent := make([]int16, HopSamples*4)
	if _, _, err := MixAtSNRExact(silent, overlapN[:HopSamples*4], 0, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject silent echo")
	}
	if _, err := VerifyExercisedMixSNR(silent, overlapN[:HopSamples*4], overlapN[:HopSamples*4], 0, 0.5); err == nil {
		t.Fatal("expected VerifyExercisedMixSNR to reject silent echo")
	}

	// Reject clipped mixes.
	loudEcho := make([]int16, HopSamples*4)
	for i := range loudEcho {
		loudEcho[i] = 28000
	}
	if _, _, err := MixAtSNRExact(loudEcho, overlapN[:HopSamples*4], 6, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject clipped int16 mix")
	}
}

func TestEchoCancellerVADZeroSelfEchoAndHighBargeInDetection(t *testing.T) {
	farEnd := SynthesizeSpeechLikePCM(777, "pt-BR", 1200, SampleRateHz)

	// 20/20 echo-only control trials MUST produce 0 false triggers.
	falseTriggers := 0
	for trial := 0; trial < 20; trial++ {
		delay := 48 + (trial%5)*24
		gain := 0.28 + float64(trial%4)*0.04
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

	// Near-end interrupts across {-3, 0, +6} dB × {pt-BR, en} MUST detect >=19/20 in < 300ms
	// with exact SNR within +-0.5 dB over the exercised prefix.
	for _, locale := range []string{"pt-BR", "en"} {
		for _, snr := range []float64{-3, 0, 6} {
			detectedUnder300 := 0
			for trial := 0; trial < 20; trial++ {
				delay := 48 + (trial%4)*24
				echo := SimulateEchoPath(farEnd, delay, 0.26)
				near := SynthesizeSpeechLikePCM(uint64(5000+trial*19+int(snr)*11), locale, 600, SampleRateHz)

				startE := FindActiveVoiceOffset(echo, 16, HopSamples, 180.0)
				startN := FindActiveVoiceOffset(near, 10, HopSamples, 180.0)
				ovStart := startE + 6*HopSamples
				ovLen := 10 * HopSamples
				mixedOv, scaledNear, err := MixAtSNRExact(echo[ovStart:ovStart+ovLen], near[startN:startN+ovLen], snr, HopSamples)
				if err != nil {
					t.Fatalf("MixAtSNRExact failed: %v", err)
				}

				aec := NewEchoCancellerVAD()
				for h := 0; h < 16; h++ {
					absS := startE + h*HopSamples
					absE := absS + HopSamples
					var micHop []int16
					if h < 6 {
						micHop = echo[absS:absE]
					} else {
						ovI := (h - 6) * HopSamples
						micHop = mixedOv[ovI : ovI+HopSamples]
					}
					dec := aec.ProcessHop(micHop, farEnd[absS:absE])
					if dec.BargeInDetected && h >= 6 {
						exN := (h - 6 + 1) * HopSamples
						if _, err := VerifyExercisedMixSNR(echo[ovStart:ovStart+exN], scaledNear[:exN], mixedOv[:exN], snr, 0.5); err != nil {
							t.Fatalf("exercised SNR verification failed: %v", err)
						}
						detectDelayMs := float64((h-6)*HopSamples) * 1000.0 / float64(SampleRateHz)
						if detectDelayMs < 300.0 {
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

func TestPCM16StrictAndContinuityChecks(t *testing.T) {
	pcm := SynthesizeSpeechLikePCM(9, "pt-BR", 300, SampleRateHz)
	raw := EncodePCM16LE(pcm)
	decoded, err := DecodePCM16LEStrict(raw)
	if err != nil {
		t.Fatalf("DecodePCM16LEStrict failed: %v", err)
	}
	if len(decoded) != len(pcm) {
		t.Fatalf("round-trip len mismatch: %d != %d", len(decoded), len(pcm))
	}
	// Odd-byte unaligned payload MUST fail strict decode.
	if _, err := DecodePCM16LEStrict(raw[:len(raw)-1]); err == nil {
		t.Fatal("expected DecodePCM16LEStrict to reject odd byte length")
	}

	if clipped, reason := DetectMidWordClip(pcm, SampleRateHz); clipped {
		t.Fatalf("clean tapered speech flagged as clipped: %s", reason)
	}
	if clipped, _ := DetectMidWordClip(make([]int16, 400), SampleRateHz); !clipped {
		t.Fatal("all-zero silent buffer should fail DetectMidWordClip")
	}

	// Abrupt mid-word cut where the very last sample happens to be 0 MUST STILL be caught!
	abruptMidWord := append([]int16(nil), pcm[:len(pcm)/2]...)
	abruptMidWord[len(abruptMidWord)-1] = 0
	if clipped, _ := DetectMidWordClip(abruptMidWord, SampleRateHz); !clipped {
		t.Fatal("abrupt mid-word cut ending near zero crossing should fail DetectMidWordClip")
	}

	// Broadband high-ZCR static / garbled decode MUST be caught!
	static := make([]int16, 4800)
	for i := range static {
		if i%2 == 0 {
			static[i] = 9000
		} else {
			static[i] = -9000
		}
	}
	if clipped, _ := DetectMidWordClip(static, SampleRateHz); !clipped {
		t.Fatal("high-ZCR static corruption should fail DetectMidWordClip")
	}

	// LocalPlaybackSink actually halts and flushes queued audio on Stop().
	sink := NewLocalPlaybackSink(2 * time.Millisecond)
	sink.Enqueue(pcm)
	sink.Start()
	ceased := sink.Stop()
	if ceased.IsZero() {
		t.Fatal("expected valid cessation timestamp from LocalPlaybackSink.Stop()")
	}
	if sink.BufferedSamples() != 0 {
		t.Fatalf("expected buffered audio flushed on Stop, got %d samples", sink.BufferedSamples())
	}
}
