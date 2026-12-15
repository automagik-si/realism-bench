package voicegate

import (
	"math"
	"os"
	"path/filepath"
	"strings"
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
	// 2-sample PCM cue (Astra R2) & 2-sample click padded with 2398 zeros (Astra R3 #7) MUST fail!
	if clipped, reason := DetectMidWordClip([]int16{200, -200}, SampleRateHz); !clipped || reason != "insufficient_analyzable_speech_duration" {
		t.Fatalf("2-sample PCM should fail DetectMidWordClip, got clipped=%v reason=%q", clipped, reason)
	}
	clickPadded := make([]int16, 2400)
	clickPadded[0], clickPadded[1] = 5000, -5000
	if clipped, reason := DetectMidWordClip(clickPadded, SampleRateHz); !clipped || reason != "insufficient_voiced_speech_duration" {
		t.Fatalf("click+zeros PCM should fail DetectMidWordClip, got clipped=%v reason=%q", clipped, reason)
	}
	// Astra R4 #7: 16 x 5ms blocks with 15x+1000, 15x-1000, 90x0 (only 20ms active) padded to 2400 samples MUST fail!
	quarterActive := make([]int16, 2400)
	for blk := 0; blk < 16; blk++ {
		base := blk * 120
		for i := 0; i < 15; i++ {
			quarterActive[base+i] = 1000
			quarterActive[base+15+i] = -1000
		}
	}
	if clipped, reason := DetectMidWordClip(quarterActive, SampleRateHz); !clipped || reason != "insufficient_voiced_speech_duration" {
		t.Fatalf("quarter-active 5ms blocks (20ms active) should fail DetectMidWordClip, got clipped=%v reason=%q", clipped, reason)
	}
	// Aligned waveform correlation catches offset/padded reuse symmetrically (#1) without false-flagging distinct speech.
	if !WaveformsCorrelated(pcm, append(make([]int16, 2400), pcm...), 0.80) {
		t.Fatal("expected WaveformsCorrelated to catch offset/padded copy on B")
	}
	seed9102 := SynthesizeSpeechLikePCM(9102, "en", 700, SampleRateHz)
	seed9102Lead250 := append(make([]int16, 250), seed9102...)
	if !WaveformsCorrelated(seed9102Lead250, seed9102, 0.80) {
		t.Fatal("expected WaveformsCorrelated to catch 250 leading zeros on A (negative lag)")
	}
	if !WaveformsCorrelated(seed9102, seed9102Lead250, 0.80) {
		t.Fatal("expected WaveformsCorrelated to catch 250 leading zeros on B (positive lag)")
	}
	if WaveformsCorrelated(pcm, SynthesizeSpeechLikePCM(99, "en", 300, SampleRateHz), 0.80) {
		t.Fatal("distinct speech clips must not be flagged as correlated")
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
	if !sink.WasActiveOnStop() {
		t.Fatal("expected WasActiveOnStop()=true when stopping actively playing sink")
	}
	emptySink := NewLocalPlaybackSink(2 * time.Millisecond)
	emptySink.Start()
	emptySink.Stop()
	if emptySink.WasActiveOnStop() || emptySink.PlayedVoiced() {
		t.Fatal("expected WasActiveOnStop()=false & PlayedVoiced()=false when stopping empty sink")
	}
	silentSink := NewLocalPlaybackSink(time.Millisecond)
	silentSink.Enqueue(make([]int16, HopSamples*4))
	silentSink.Start()
	time.Sleep(5 * time.Millisecond)
	silentSink.Stop()
	if silentSink.PlayedVoiced() {
		t.Fatal("expected PlayedVoiced()=false when only silence was played")
	}
	// Astra R4 #3: three isolated 5000-valued spikes at offsets 0, 400, 800 in silent PCM MUST NOT unlock voiced playout!
	spikes := make([]int16, 2400)
	spikes[0], spikes[400], spikes[800] = 5000, 5000, 5000
	if IsSustainedVoicedHop(spikes[:400]) {
		t.Fatal("single isolated 5000-valued spike must fail IsSustainedVoicedHop")
	}
	spikeSink := NewLocalPlaybackSink(time.Millisecond)
	spikeSink.Enqueue(spikes)
	spikeSink.Start()
	time.Sleep(10 * time.Millisecond)
	spikeSink.Stop()
	if spikeSink.PlayedVoiced() {
		t.Fatal("expected PlayedVoiced()=false when only isolated spikes were played")
	}
	// Clean speech unlocks sustained voiced playout after 3 sustained hops.
	voicedSink := NewLocalPlaybackSink(time.Millisecond)
	voicedSink.Enqueue(pcm)
	voicedSink.Start()
	select {
	case <-voicedSink.VoicedPlayedCh():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected sustained voiced speech to unlock VoicedPlayedCh")
	}
	voicedSink.Stop()
	if !voicedSink.PlayedVoiced() {
		t.Fatal("expected PlayedVoiced()=true after sustained voiced playout")
	}
	// TrimSilenceEdges preserves active speech and removes leading/trailing silent hops.
	padded := append(make([]int16, HopSamples*5), pcm...)
	padded = append(padded, make([]int16, HopSamples*5)...)
	trimmed := TrimSilenceEdges(padded, HopSamples, 150.0)
	if len(trimmed) >= len(padded) || ComputeRMS(trimmed[:HopSamples]) < 150.0 {
		t.Fatalf("expected TrimSilenceEdges to trim leading/trailing silence, got len=%d (was %d)", len(trimmed), len(padded))
	}
}

func TestWebEchoDetectorExercisesRealR5VoiceEchoModuleIfPresent(t *testing.T) {
	const r5Mod = "/home/namastex/workspace/repos/alex-harness-voice-v3/apps/web/src/lib/voiceEcho.ts"
	if _, err := os.Stat(r5Mod); err != nil {
		t.Skip("alex-harness R5 voiceEcho.ts not present on this host")
	}
	det, err := newWebEchoDetector(r5Mod)
	if err != nil {
		t.Fatalf("newWebEchoDetector: %v", err)
	}
	defer det.Close()

	farEnd := SynthesizeSpeechLikePCM(777, "pt-BR", 800, SampleRateHz)
	echo := SimulateEchoPath(farEnd, 48, 0.30)
	for h := 0; h < 20; h++ {
		if dec, err := det.Step(echo[h*HopSamples:(h+1)*HopSamples], farEnd[h*HopSamples:(h+1)*HopSamples]); err != nil || dec.BargeInDetected {
			t.Fatalf("R5 echo step %d failed: err=%v bargeIn=%v", h, err, dec.BargeInDetected)
		}
	}
	if err := det.Reset(); err != nil {
		t.Fatal(err)
	}
	near := SynthesizeSpeechLikePCM(999, "en", 500, SampleRateHz)
	sE, sN := FindActiveVoiceOffset(echo, 16, HopSamples, 180.0), FindActiveVoiceOffset(near, 10, HopSamples, 180.0)
	mixed, _, err := MixAtSNRExact(echo[sE+6*HopSamples:sE+16*HopSamples], near[sN:sN+10*HopSamples], 6.0, HopSamples)
	if err != nil {
		t.Fatal(err)
	}
	triggered := false
	for h := 0; h < 16 && !triggered; h++ {
		mic := echo[sE+h*HopSamples : sE+(h+1)*HopSamples]
		if h >= 6 {
			mic = mixed[(h-6)*HopSamples : (h-5)*HopSamples]
		}
		dec, err := det.Step(mic, farEnd[sE+h*HopSamples:sE+(h+1)*HopSamples])
		if err != nil {
			t.Fatal(err)
		}
		triggered = h >= 6 && dec.BargeInDetected
	}
	if !triggered {
		t.Fatal("expected R5 webEchoDetector to detect +6 dB near-end double-talk")
	}
}

// synthesizeRealisticBurstySpeechPCM builds a deterministic 24 kHz speech-like clip exhibiting
// real VoxCPM2 acoustic features: leading silence, quiet breath onset, voiced formants,
// broadband high-frequency fricative/plosive bursts, and brief 16.67 ms stop-consonant micro-pauses.
func synthesizeRealisticBurstySpeechPCM(seed uint64, locale string, leadSilenceMs int, pauseHopIdx int) []int16 {
	state := seed ^ 0xA5A5A5A55A5A5A5A
	nextRand := func() float64 {
		state = state*6364136223846793005 + 1442695040888963407
		return (float64(state>>32)/float64(1<<32))*2.0 - 1.0
	}

	leadSamples := (leadSilenceMs * SampleRateHz) / 1000
	breathSamples := HopSamples // 16.67 ms low-energy breath (~40 RMS) that previously froze cold NLMS
	body := SynthesizeSpeechLikePCM(seed+17, locale, 1100, SampleRateHz)

	// Inject realistic broadband fricatives / plosive bursts (high-freq transients) and dynamic swings.
	var prevNoise float64
	for h := 0; h < len(body)/HopSamples; h++ {
		s := h * HopSamples
		e := s + HopSamples
		switch h % 9 {
		case 2:
			// High-frequency fricative (/s/, /sh/) burst: high-pass filtered broadband noise + voice.
			for i := s; i < e; i++ {
				n := nextRand()
				hp := n - 0.85*prevNoise
				prevNoise = n
				body[i] = clampInt16(float64(body[i])*0.4 + hp*5200.0)
			}
		case 5:
			// Plosive consonant burst (/p/, /t/, /k/) with sharp attack.
			for i := s; i < e; i++ {
				env := math.Exp(-float64(i-s) / 90.0)
				body[i] = clampInt16(float64(body[i])*0.8 + nextRand()*9500.0*env)
			}
		case 7:
			// Brief natural 16.67 ms dip (rms ~25-35) between words/consonants.
			for i := s; i < e; i++ {
				body[i] = clampInt16(float64(body[i]) * 0.008)
			}
		}
	}
	// Optionally inject an explicit micro-pause hop (rms ~0 or ~25) inside the voiced body.
	if pauseHopIdx >= 0 && (pauseHopIdx+1)*HopSamples <= len(body) {
		ps := pauseHopIdx * HopSamples
		for i := ps; i < ps+HopSamples; i++ {
			if seed%2 == 0 {
				body[i] = 0
			} else {
				body[i] = clampInt16(nextRand() * 35.0)
			}
		}
	}

	out := make([]int16, 0, leadSamples+breathSamples+len(body))
	out = append(out, make([]int16, leadSamples)...)
	for i := 0; i < breathSamples; i++ {
		out = append(out, clampInt16(nextRand()*65.0))
	}
	out = append(out, body...)
	return out
}

func TestRealSpeechEchoCancellerZeroFalseTriggersAndFastDoubleTalk(t *testing.T) {
	// (a) 20/20 echo-only control trials on realistic bursty/voiced+paused speech clips
	// MUST produce 0/20 client false triggers across varying delays, gains, leading silences,
	// quiet breaths, fricatives, plosives, and inter-word pauses.
	falseTriggers := 0
	for trial := 0; trial < 20; trial++ {
		locale := "pt-BR"
		if trial%2 == 1 {
			locale = "en"
		}
		leadMs := 80 + (trial%5)*45 // 80 ms .. 260 ms leading silence
		farEnd := synthesizeRealisticBurstySpeechPCM(uint64(900+trial*31), locale, leadMs, 8+(trial%6))
		delay := 48 + (trial%5)*24 // 2 ms .. 6 ms speaker-to-mic delay
		gain := 0.24 + float64(trial%5)*0.04
		echo := SimulateEchoPath(farEnd, delay, gain)

		aec := NewEchoCancellerVAD()
		maxHops := len(echo) / HopSamples
		if maxHops > 50 {
			maxHops = 50
		}
		for h := 0; h < maxHops; h++ {
			s := h * HopSamples
			e := s + HopSamples
			dec := aec.ProcessHop(echo[s:e], farEnd[s:e])
			if dec.BargeInDetected {
				falseTriggers++
				t.Errorf("echo-only trial %d (locale=%s delay=%d gain=%.2f leadMs=%d) false-triggered at hop %d (resRMS=%.1f farRMS=%.1f)",
					trial+1, locale, delay, gain, leadMs, h, dec.ResidualRMS, dec.FarEndRMS)
				break
			}
		}
	}
	if falseTriggers != 0 {
		t.Fatalf("expected 0/20 echo-only false triggers on realistic bursty speech, got %d/20", falseTriggers)
	}

	// Also test multi-clause speech with a long 250ms silence gap followed by a sudden loud
	// plosive/fricative restart so AEC must stay converged across silence without false triggering.
	clause1 := synthesizeRealisticBurstySpeechPCM(12345, "pt-BR", 140, 6)
	longPause := make([]int16, (250*SampleRateHz)/1000)
	clause2 := synthesizeRealisticBurstySpeechPCM(67890, "en", 0, 4)
	multiClause := make([]int16, 0, len(clause1)+len(longPause)+len(clause2))
	multiClause = append(multiClause, clause1...)
	multiClause = append(multiClause, longPause...)
	multiClause = append(multiClause, clause2...)
	multiEcho := SimulateEchoPath(multiClause, 120, 0.36)
	aecMulti := NewEchoCancellerVAD()
	for h := 0; h < len(multiEcho)/HopSamples; h++ {
		s := h * HopSamples
		dec := aecMulti.ProcessHop(multiEcho[s:s+HopSamples], multiClause[s:s+HopSamples])
		if dec.BargeInDetected {
			t.Fatalf("multi-clause speech with 250ms silence gap false-triggered at hop %d (resRMS=%.1f farRMS=%.1f)",
				h, dec.ResidualRMS, dec.FarEndRMS)
		}
	}

	// (b) 20/20 exact exercised-window SNR (0/-3/+6 dB within +-0.5 dB) AND <300 ms detection
	// on realistic far-end clips containing leading silence & interior micro-pauses.
	const convergeHops = 6
	const targetOverlapHops = 10
	for _, locale := range []string{"pt-BR", "en"} {
		for _, snr := range []float64{-3, 0, 6} {
			passed := 0
			for trial := 0; trial < 20; trial++ {
				leadMs := 100 + (trial%4)*50 // 100..250 ms leading silence
				farEnd := synthesizeRealisticBurstySpeechPCM(uint64(3000+trial*29+int(snr+10)*7), locale, leadMs, 10+(trial%4))
				nearRaw := synthesizeRealisticBurstySpeechPCM(uint64(7000+trial*43+int(snr+10)*13), locale, 60+(trial%3)*40, -1)
				delay := 48 + (trial%4)*24
				gain := 0.24 + float64(trial%3)*0.03
				echo := SimulateEchoPath(farEnd, delay, gain)

				startE := FindActiveVoiceWindow(echo, convergeHops, targetOverlapHops, HopSamples, 150.0, 90.0)
				startN := FindActiveVoiceWindow(nearRaw, 0, targetOverlapHops, HopSamples, 150.0, 90.0)
				if startE < 0 || startN < 0 {
					t.Fatalf("locale=%s snr=%.0fdB trial=%d: failed finding active voice window (startE=%d startN=%d)",
						locale, snr, trial+1, startE, startN)
				}
				ovStart := startE + convergeHops*HopSamples
				ovLen := targetOverlapHops * HopSamples
				mixedOv, scaledNear, err := MixAtSNRExact(echo[ovStart:ovStart+ovLen], nearRaw[startN:startN+ovLen], snr, HopSamples)
				if err != nil {
					t.Fatalf("locale=%s snr=%.0fdB trial=%d: MixAtSNRExact failed: %v", locale, snr, trial+1, err)
				}

				aec := NewEchoCancellerVAD()
				if startE > 0 {
					aec.PrimeReference(farEnd[:startE])
				}
				detected := false
				for h := 0; h < convergeHops+targetOverlapHops; h++ {
					absS := startE + h*HopSamples
					absE := absS + HopSamples
					var micHop []int16
					if h < convergeHops {
						micHop = echo[absS:absE]
					} else {
						ovI := (h - convergeHops) * HopSamples
						micHop = mixedOv[ovI : ovI+HopSamples]
					}
					dec := aec.ProcessHop(micHop, farEnd[absS:absE])
					if h < convergeHops && dec.BargeInDetected {
						t.Fatalf("locale=%s snr=%.0fdB trial=%d: premature trigger during convergence hop %d",
							locale, snr, trial+1, h)
					}
					if h >= convergeHops && dec.BargeInDetected {
						exN := (h - convergeHops + 1) * HopSamples
						gotSNR, err := VerifyExercisedMixSNR(echo[ovStart:ovStart+exN], scaledNear[:exN], mixedOv[:exN], snr, 0.5)
						if err != nil {
							t.Fatalf("locale=%s snr=%.0fdB trial=%d: VerifyExercisedMixSNR failed: %v (got=%.2fdB)",
								locale, snr, trial+1, err, gotSNR)
						}
						detectDelayMs := float64((h-convergeHops)*HopSamples) * 1000.0 / float64(SampleRateHz)
						if detectDelayMs < 300.0 {
							detected = true
							passed++
						}
						break
					}
				}
				if !detected {
					t.Errorf("locale=%s snr=%.0fdB trial=%d: barge-in not detected under 300ms", locale, snr, trial+1)
				}
			}
			if passed != 20 {
				t.Fatalf("locale=%s snr=%.0fdB: expected 20/20 passed with exact SNR, got %d/20", locale, snr, passed)
			}
		}
	}
}

func TestMixAtSNRExactNaturalMicroPausesAndStrictRejections(t *testing.T) {
	// Natural voiced clip with 160ms leading silence + 2 interior 16.67ms micro-pauses (rms=0 & rms=25).
	farEnd := SynthesizeSpeechLikePCM(555, "pt-BR", 900, SampleRateHz)
	echo := SimulateEchoPath(farEnd, 72, 0.26)
	lead := make([]int16, (160*SampleRateHz)/1000)
	echoWithLead := append(lead, echo...)
	// Inject a zero micro-pause hop and a low-RMS micro-pause hop inside the overlap region.
	base := FindActiveVoiceWindow(echoWithLead, 6, 10, HopSamples, 150.0, 90.0)
	if base <= 0 {
		t.Fatalf("expected FindActiveVoiceWindow to skip 160ms leading silence, got %d", base)
	}
	ovStart := base + 6*HopSamples
	ovEcho := append([]int16(nil), echoWithLead[ovStart:ovStart+10*HopSamples]...)
	for i := 4 * HopSamples; i < 5*HopSamples; i++ {
		ovEcho[i] = 0 // 16.67ms zero micro-pause at hop 4
	}
	for i := 8 * HopSamples; i < 9*HopSamples; i++ {
		ovEcho[i] = 25 // 16.67ms quiet micro-pause at hop 8
	}

	near := SynthesizeSpeechLikePCM(888, "pt-BR", 500, SampleRateHz)
	startN := FindActiveVoiceOffset(near, 10, HopSamples, 180.0)
	ovNear := near[startN : startN+10*HopSamples]

	for _, targetSNR := range []float64{-3, 0, 6} {
		mixed, scaledNear, err := MixAtSNRExact(ovEcho, ovNear, targetSNR, HopSamples)
		if err != nil {
			t.Fatalf("MixAtSNRExact(%.0fdB) failed on speech with micro-pauses: %v", targetSNR, err)
		}
		for hops := 1; hops <= 10; hops++ {
			n := hops * HopSamples
			gotSNR, err := VerifyExercisedMixSNR(ovEcho[:n], scaledNear[:n], mixed[:n], targetSNR, 0.5)
			if err != nil {
				t.Fatalf("target %.0fdB prefix %d hops failed: %v (got=%.2fdB)", targetSNR, hops, err, gotSNR)
			}
		}
	}

	// (c) Silent, sparse, and clipped mixes MUST still be strictly rejected!
	silent := make([]int16, 10*HopSamples)
	if _, _, err := MixAtSNRExact(silent, ovNear, 0, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject all-silent echo")
	}
	if _, _, err := MixAtSNRExact(ovEcho, silent, 0, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject all-silent near-end")
	}
	// Sparse window: 8/10 hops silent, only 2/10 loud -> MUST be rejected!
	sparseEcho := make([]int16, 10*HopSamples)
	copy(sparseEcho[0:2*HopSamples], ovEcho[0:2*HopSamples])
	if _, _, err := MixAtSNRExact(sparseEcho, ovNear, 0, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject sparse mostly-silent echo window")
	}
	// Clipped mix -> MUST be rejected!
	loudEcho := make([]int16, 4*HopSamples)
	for i := range loudEcho {
		loudEcho[i] = 26000
	}
	if _, _, err := MixAtSNRExact(loudEcho, ovNear[:4*HopSamples], 6, HopSamples); err == nil {
		t.Fatal("expected MixAtSNRExact to reject clipped int16 mix")
	}
	// VerifyExercisedMixSNR MUST reject silent windows and clipped buffers.
	if _, err := VerifyExercisedMixSNR(silent[:4*HopSamples], ovNear[:4*HopSamples], ovNear[:4*HopSamples], 0, 0.5); err == nil {
		t.Fatal("expected VerifyExercisedMixSNR to reject silent echo window")
	}
	clipped := make([]int16, 4*HopSamples)
	for i := range clipped {
		clipped[i] = math.MaxInt16
	}
	if _, err := VerifyExercisedMixSNR(ovEcho[:4*HopSamples], ovNear[:4*HopSamples], clipped, 0, 0.5); err == nil {
		t.Fatal("expected VerifyExercisedMixSNR to reject clipped mixed window")
	}
}

func TestRound6PartAWindowingCorrelationAndFinding5UnderrunReset(t *testing.T) {
	// Part A: FindActiveVoiceWindow accepts strong natural speech (>= 75% hops RMS >= 150,
	// overall RMS >= 400) even with brief 16-33ms consonant dips at overlap onset, while
	// strictly rejecting sparse/silent windows and preserving +-0.5 dB MixAtSNRExact accuracy.
	speech := SynthesizeSpeechLikePCM(4242, "pt-BR", 700, SampleRateHz)
	withDips := append([]int16(nil), speech[:20*HopSamples]...)
	// Inject 33ms dip right at overlap onset (hops 6..7) and 16.67ms dip at hop 13 (17/20 = 85% voiced >= 75%).
	for _, dipHop := range []int{6, 7, 13} {
		for i := dipHop * HopSamples; i < (dipHop+1)*HopSamples; i++ {
			withDips[i] = 10
		}
	}
	off := FindActiveVoiceWindow(withDips, 6, 10, HopSamples, 400.0, 150.0)
	if off < 0 {
		t.Fatal("expected FindActiveVoiceWindow to accept strong natural speech with 16-33ms dips (>=75% voiced, RMS>=400)")
	}
	echoDips := SimulateEchoPath(withDips, 48, 0.30)
	near := SynthesizeSpeechLikePCM(7331, "pt-BR", 500, SampleRateHz)
	startE := FindActiveVoiceWindow(echoDips, 6, 10, HopSamples, 150.0, 90.0)
	startN := FindActiveVoiceWindow(near, 0, 10, HopSamples, 150.0, 90.0)
	if startE < 0 || startN < 0 {
		t.Fatalf("expected active window on echo with natural dips, got startE=%d startN=%d", startE, startN)
	}
	ovE := echoDips[startE+6*HopSamples : startE+16*HopSamples]
	ovN := near[startN : startN+10*HopSamples]
	mixed, scaled, err := MixAtSNRExact(ovE, ovN, 0.0, HopSamples)
	if err != nil {
		t.Fatalf("MixAtSNRExact failed on natural-dip window: %v", err)
	}
	if _, err := VerifyExercisedMixSNR(ovE[:4*HopSamples], scaled[:4*HopSamples], mixed[:4*HopSamples], 0.0, 0.5); err != nil {
		t.Fatalf("VerifyExercisedMixSNR failed on natural-dip window: %v", err)
	}
	// Sparse window (< 75% voiced, only 8/16 hops voiced) MUST still return -1.
	sparse := make([]int16, 16*HopSamples)
	for _, vh := range []int{0, 2, 4, 6, 8, 10, 12, 14} {
		copy(sparse[vh*HopSamples:(vh+1)*HopSamples], speech[vh*HopSamples:(vh+1)*HopSamples])
	}
	if got := FindActiveVoiceWindow(sparse, 6, 10, HopSamples, 400.0, 150.0); got >= 0 {
		t.Fatalf("expected FindActiveVoiceWindow to reject sparse 50%% voiced window, got %d", got)
	}

	// Part A: WaveformsCorrelated(..., 0.72) catches identical/scaled/offset/echo copies
	// while NOT falsely rejecting two distinct PT-BR speakers with similar pitch sharing a brief 50ms vowel.
	spkA := SynthesizeSpeechLikePCM(1101, "pt-BR", 800, SampleRateHz)
	spkB := SynthesizeSpeechLikePCM(2202, "pt-BR", 800, SampleRateHz)
	// Inject a shared 50ms vowel segment (3 hops) into spkB to mimic two PT-BR voices hitting the same vowel.
	copy(spkB[8*HopSamples:11*HopSamples], spkA[4*HopSamples:7*HopSamples])
	if WaveformsCorrelated(spkA, spkB, 0.72) {
		t.Fatal("distinct PT-BR speakers sharing only a brief 50ms vowel must not fail WaveformsCorrelated at 0.72")
	}
	scaledCopy := make([]int16, len(spkA))
	for i, s := range spkA {
		scaledCopy[i] = int16(float64(s) * 0.25)
	}
	if !WaveformsCorrelated(spkA, append(make([]int16, 600), scaledCopy...), 0.72) {
		t.Fatal("expected WaveformsCorrelated(0.72) to catch scaled+shifted copy")
	}
	if !WaveformsCorrelated(spkA, SimulateEchoPath(spkA, 72, 0.30), 0.72) {
		t.Fatal("expected WaveformsCorrelated(0.72) to catch echo-filtered copy")
	}

	// Astra R5 Finding #5 (#3 sustained playout): 3 isolated voiced hops arriving separated by
	// underrun playback ticks with queued silence after the 3rd MUST NOT unlock PlayedVoiced()!
	voicedHop := speech[4*HopSamples : 5*HopSamples]
	if !IsSustainedVoicedHop(voicedHop) {
		t.Fatal("test fixture hop should be sustained voiced")
	}
	underrunSink := NewLocalPlaybackSink(2 * time.Millisecond)
	underrunSink.Start()
	for i := 0; i < 3; i++ {
		underrunSink.Enqueue(voicedHop)
		if i < 2 {
			// Let sink consume the hop and hit empty underrun ticks before next hop arrives.
			time.Sleep(15 * time.Millisecond)
		} else {
			underrunSink.Enqueue(make([]int16, 6*HopSamples))
			time.Sleep(25 * time.Millisecond)
		}
	}
	underrunSink.Stop()
	if underrunSink.PlayedVoiced() {
		t.Fatal("isolated voiced hops separated by underrun ticks must NOT unlock PlayedVoiced()")
	}
}

func TestRound7AstraR6WaveformsCorrelatedExactLagResidues(t *testing.T) {
	// Astra R6 #6: WaveformsCorrelated(a, a, 0.72) and padded/shifted copies across ALL lag residues
	// (including odd-offset leading silence like 2001 samples and paddings 600, 1600, 24000) MUST match,
	// while distinct realistic voice waveforms remain uncorrelated.
	baseA := SynthesizeSpeechLikePCM(31415, "en", 2500, SampleRateHz)
	baseB := SynthesizeSpeechLikePCM(27182, "pt-BR", 2500, SampleRateHz)
	// Inject 2001 samples of quiet lead (lag residue 1 mod 4) to mimic en/clip_03.wav alignment.
	clipA := append(make([]int16, 2001), baseA...)
	if !WaveformsCorrelated(clipA, clipA, 0.72) {
		t.Fatal("WaveformsCorrelated(clipA, clipA, 0.72) missed exact self-alignment at odd lag 2001")
	}
	for _, pad := range []int{0, 1, 2, 3, 250, 600, 1600, 24000} {
		padded := append(make([]int16, pad), clipA...)
		if !WaveformsCorrelated(clipA, padded, 0.72) {
			t.Fatalf("WaveformsCorrelated(clipA, pad=%d, 0.72) missed padded copy", pad)
		}
		if !WaveformsCorrelated(padded, clipA, 0.72) {
			t.Fatalf("WaveformsCorrelated(pad=%d, clipA, 0.72) missed reverse padded copy", pad)
		}
	}
	if WaveformsCorrelated(clipA, baseB, 0.72) {
		t.Fatal("distinct realistic voice waveforms must not false-correlate at 0.72")
	}

	// If local real near-end WAVs are present on disk, verify 100% self/padded correlation
	// (including en/clip_03.wav and 600/1600/24000 paddings) AND zero cross-clip false positives!
	const localDir = "/var/tmp/gt-voicegate/near-end-clips-24k"
	if info, err := os.Stat(localDir); err == nil && info.IsDir() {
		type namedClip struct {
			name string
			pcm  []int16
		}
		var clips []namedClip
		for _, loc := range []string{"en", "pt-BR"} {
			entries, rErr := os.ReadDir(filepath.Join(localDir, loc))
			if rErr != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".wav") {
					continue
				}
				p := filepath.Join(localDir, loc, e.Name())
				pcm, lErr := LoadMonoWAV24k(p)
				if lErr != nil {
					t.Fatalf("LoadMonoWAV24k(%s) failed: %v", p, lErr)
				}
				clips = append(clips, namedClip{name: loc + "/" + e.Name(), pcm: pcm})
			}
		}
		for _, c := range clips {
			if !WaveformsCorrelated(c.pcm, c.pcm, 0.72) {
				t.Fatalf("WaveformsCorrelated(%s, self, 0.72) returned false", c.name)
			}
			for _, pad := range []int{1, 2, 3, 600, 1600, 24000} {
				padded := append(make([]int16, pad), c.pcm...)
				if !WaveformsCorrelated(c.pcm, padded, 0.72) {
					t.Fatalf("WaveformsCorrelated(%s, pad=%d, 0.72) returned false", c.name, pad)
				}
				if !WaveformsCorrelated(padded, c.pcm, 0.72) {
					t.Fatalf("WaveformsCorrelated(pad=%d, %s, 0.72) returned false", pad, c.name)
				}
			}
		}
		for i := range clips {
			for j := i + 1; j < len(clips); j++ {
				if WaveformsCorrelated(clips[i].pcm, clips[j].pcm, 0.72) {
					t.Fatalf("distinct real clips %s and %s falsely correlated at 0.72", clips[i].name, clips[j].name)
				}
			}
		}
	}
}

func TestLockstepPlaybackSinkExhaustionAndCPULoadPacing(t *testing.T) {
	speech := SynthesizeSpeechLikePCM(4242, "pt-BR", 1000, SampleRateHz)
	voiced := TrimSilenceEdges(speech, HopSamples, 150.0)
	if len(voiced) < 36*HopSamples {
		t.Fatalf("expected >= 36 voiced hops, got %d samples", len(voiced))
	}
	cue := voiced[:36*HopSamples]

	// 1. Exhausted cue MUST stay inactive across additional detector hops (no fabricated/re-enqueued PCM).
	exhausted := NewLockstepPlaybackSink()
	exhausted.Enqueue(cue[:8*HopSamples])
	exhausted.Start()
	for h := 0; h < 8; h++ {
		exhausted.StepHop()
	}
	if got := exhausted.BufferedSamples(); got != 0 {
		t.Fatalf("expected 0 buffered samples after exhausting 8-hop cue, got %d", got)
	}
	// Extra detector hops past cue exhaustion must keep queue at 0.
	for h := 0; h < 6; h++ {
		exhausted.StepHop()
		if got := exhausted.BufferedSamples(); got != 0 {
			t.Fatalf("expected exhausted sink to stay at 0 samples on extra hop %d, got %d", h, got)
		}
	}
	exhausted.Stop()
	if exhausted.WasActiveOnStop() {
		t.Fatal("expected WasActiveOnStop()=false when cue ran out before Stop()")
	}

	// 2. Exhausted cue stays inactive until genuinely fresh PCM arrives, then becomes active again.
	resumed := NewLockstepPlaybackSink()
	resumed.Enqueue(cue[:6*HopSamples])
	resumed.Start()
	for h := 0; h < 8; h++ {
		resumed.StepHop()
	}
	if got := resumed.BufferedSamples(); got != 0 {
		t.Fatalf("expected 0 buffered samples while exhausted, got %d", got)
	}
	freshDelta := cue[6*HopSamples : 10*HopSamples]
	resumed.Enqueue(freshDelta)
	if got := resumed.BufferedSamples(); got != len(freshDelta) {
		t.Fatalf("expected %d buffered samples after fresh delta, got %d", len(freshDelta), got)
	}
	resumed.StepHop()
	if got := resumed.BufferedSamples(); got != len(freshDelta)-HopSamples {
		t.Fatalf("expected %d buffered samples after 1 hop of fresh delta, got %d", len(freshDelta)-HopSamples, got)
	}
	resumed.Stop()
	if !resumed.WasActiveOnStop() {
		t.Fatal("expected WasActiveOnStop()=true after genuinely fresh PCM arrived before Stop()")
	}

	// 3. Multi-hop playout stays in lockstep with detection under simulated CPU stalls without underrun.
	paced := NewLockstepPlaybackSink()
	paced.Enqueue(cue) // 36 hops
	paced.Start()
	for h := 0; h < 16; h++ {
		if h == 5 || h == 11 {
			// Simulate heavy CPU stall far longer than a 16.67ms wall-clock hop interval.
			time.Sleep(40 * time.Millisecond)
		}
		paced.StepHop()
	}
	wantRemaining := (36 - 16) * HopSamples
	if got := paced.BufferedSamples(); got != wantRemaining {
		t.Fatalf("expected exact lockstep remaining %d samples after 16 hops under CPU stall, got %d", wantRemaining, got)
	}
	if !paced.PlayedVoiced() {
		t.Fatal("expected PlayedVoiced()=true after 16 voiced lockstep hops")
	}
	paced.Stop()
	if !paced.WasActiveOnStop() {
		t.Fatal("expected WasActiveOnStop()=true on active lockstep sink")
	}
	if got := paced.BufferedSamples(); got != 0 {
		t.Fatalf("expected buffered audio flushed on Stop(), got %d", got)
	}
}
