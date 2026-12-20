package hw

import (
	"math"
	"testing"
	"time"
)

func genSineFrame(freqHz, amp float64, frameIdx int) []float64 {
	out := make([]float64, barkFrameSize)
	for i := 0; i < barkFrameSize; i++ {
		t := float64(frameIdx*barkFrameSize+i) / barkSampleRate
		out[i] = amp * math.Sin(2.0*math.Pi*freqHz*t)
	}
	return out
}

func TestBarkAnalyzerDetectsBarksAndRejectsNoise(t *testing.T) {
	a := NewBarkAnalyzer("medium")
	base := time.Now()
	step := 20 * time.Millisecond

	// 1. Warm up noise floor with quiet ambient hum (-44 dB)
	for i := 0; i < 30; i++ {
		if a.ProcessFloatFrame(genSineFrame(500, 0.008, i), base.Add(time.Duration(i)*step)) {
			t.Fatal("false positive during quiet warmup")
		}
	}

	// 2. Low-frequency rumble (120 Hz loud) must be rejected by 300-1800 Hz bandpass
	t0 := base.Add(1 * time.Second)
	for b := 0; b < 3; b++ {
		for i := 0; i < 8; i++ {
			if a.ProcessFloatFrame(genSineFrame(120, 0.45, i), t0.Add(time.Duration(b*20+i)*step)) {
				t.Fatal("low-frequency 120 Hz rumble should not trigger bark detection")
			}
		}
		for i := 8; i < 16; i++ {
			if a.ProcessFloatFrame(genSineFrame(500, 0.008, i), t0.Add(time.Duration(b*20+i)*step)) {
				t.Fatal("false positive after rumble")
			}
		}
	}

	// 3. Continuous loud tone (> 1 second, like speech/TV/vacuum) must be rejected
	t1 := base.Add(4 * time.Second)
	for i := 0; i < 55; i++ {
		if a.ProcessFloatFrame(genSineFrame(750, 0.35, i), t1.Add(time.Duration(i)*step)) {
			t.Fatal("continuous 1.1s tone should not trigger bark detection")
		}
	}
	// Let noise floor settle back down
	t2 := base.Add(6 * time.Second)
	for i := 0; i < 40; i++ {
		a.ProcessFloatFrame(genSineFrame(500, 0.008, i), t2.Add(time.Duration(i)*step))
	}

	// 4. Two short impulsive 700 Hz bark bursts (160 ms each) -> MUST detect!
	t3 := base.Add(8 * time.Second)
	detected := false
	for b := 0; b < 2; b++ {
		for i := 0; i < 8; i++ { // 160 ms bark
			if a.ProcessFloatFrame(genSineFrame(700, 0.35, i), t3.Add(time.Duration(b*20+i)*step)) {
				detected = true
			}
		}
		for i := 8; i < 18; i++ { // 200 ms pause
			if a.ProcessFloatFrame(genSineFrame(500, 0.008, i), t3.Add(time.Duration(b*20+i)*step)) {
				detected = true
			}
		}
	}
	if !detected {
		t.Fatal("expected two 160ms 700Hz bark bursts to trigger detection")
	}

	// 5. Auto-mute window must suppress even loud bark bursts
	a.MuteFor(2 * time.Second)
	now := time.Now()
	for b := 0; b < 2; b++ {
		for i := 0; i < 8; i++ {
			if a.ProcessFloatFrame(genSineFrame(700, 0.6, i), now.Add(time.Duration(b*15+i)*step)) {
				t.Fatal("bark detected while muted")
			}
		}
		for i := 8; i < 14; i++ {
			if a.ProcessFloatFrame(genSineFrame(500, 0.008, i), now.Add(time.Duration(b*15+i)*step)) {
				t.Fatal("bark detected while muted")
			}
		}
	}
}
