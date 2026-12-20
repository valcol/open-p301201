package hw

import (
	"math"
	"strings"
	"sync"
	"time"
)

const (
	barkSampleRate = 8000.0
	barkFrameSize  = 160 // 20 ms at 8 kHz
)

// biquad implements a lightweight 2nd-order IIR filter for 300-1800 Hz bark band extraction.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	z1, z2             float64
}

func newBandpassBiquad(sampleRate, centerHz, q float64) biquad {
	w0 := 2.0 * math.Pi * centerHz / sampleRate
	alpha := math.Sin(w0) / (2.0 * q)
	cosW0 := math.Cos(w0)
	a0 := 1.0 + alpha
	return biquad{
		b0: alpha / a0,
		b1: 0,
		b2: -alpha / a0,
		a1: (-2.0 * cosW0) / a0,
		a2: (1.0 - alpha) / a0,
	}
}

func (f *biquad) process(x float64) float64 {
	y := f.b0*x + f.z1
	f.z1 = f.b1*x - f.a1*y + f.z2
	f.z2 = f.b2*x - f.a2*y
	return y
}

// BarkAnalyzer performs real-time acoustic bark detection on 8 kHz audio frames (20 ms / 160 samples).
// It combines an adaptive ambient noise floor, 300-1800 Hz bandpass energy ratio, impulsive burst duration
// (60-480 ms), and burst confirmation to minimize false positives from fans, speech, TV, or door slams.
type BarkAnalyzer struct {
	mu          sync.Mutex
	sensitivity string // "low", "medium", "high"
	bp          biquad

	noiseFloorDB float64
	initialized  bool

	inBurst     bool
	burstFrames int
	burstPeakDB float64
	bursts      []time.Time // timestamps of recent qualifying bark bursts
	muteUntil   time.Time
}

func NewBarkAnalyzer(sensitivity string) *BarkAnalyzer {
	return &BarkAnalyzer{
		sensitivity:  normalizeBarkSensitivity(sensitivity),
		bp:           newBandpassBiquad(barkSampleRate, 950.0, 0.72), // ~350-1850 Hz passband
		noiseFloorDB: -50.0,
	}
}

func normalizeBarkSensitivity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low":
		return "low"
	case "high":
		return "high"
	default:
		return "medium"
	}
}

func (a *BarkAnalyzer) SetSensitivity(s string) {
	a.mu.Lock()
	a.sensitivity = normalizeBarkSensitivity(s)
	a.mu.Unlock()
}

// MuteFor suppresses bark detection for the given duration (e.g. while playing call sounds, throwing, or moving PTZ).
func (a *BarkAnalyzer) MuteFor(d time.Duration) {
	a.mu.Lock()
	until := time.Now().Add(d)
	if until.After(a.muteUntil) {
		a.muteUntil = until
	}
	a.inBurst = false
	a.burstFrames = 0
	a.bursts = nil
	a.mu.Unlock()
}

// ProcessULawFrame feeds a 20 ms G.711 u-law frame (typically 160 bytes) and returns true when a bark event is confirmed.
func (a *BarkAnalyzer) ProcessULawFrame(ulaw []byte, now time.Time) bool {
	if len(ulaw) < 80 {
		return false
	}
	samples := make([]float64, len(ulaw))
	for i, u := range ulaw {
		samples[i] = float64(uLawToLinear(u)) / 32768.0
	}
	return a.ProcessFloatFrame(samples, now)
}

// ProcessFloatFrame analyzes one normalized [-1, 1] 8 kHz audio frame (~20 ms) and returns true on confirmed bark detection.
func (a *BarkAnalyzer) ProcessFloatFrame(samples []float64, now time.Time) bool {
	if len(samples) < 80 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	// Always run samples through the bandpass filter to keep filter state warm
	var totalSq, bandSq float64
	for _, x := range samples {
		totalSq += x * x
		y := a.bp.process(x)
		bandSq += y * y
	}
	if now.Before(a.muteUntil) {
		a.inBurst = false
		a.burstFrames = 0
		return false
	}

	n := float64(len(samples))
	rms := math.Sqrt(totalSq/n + 1e-12)
	frameDB := 20.0 * math.Log10(rms)
	bandRatio := bandSq / (totalSq + 1e-12)

	if !a.initialized {
		a.noiseFloorDB = math.Max(-58.0, math.Min(-24.0, frameDB))
		a.initialized = true
		return false
	}

	// Sensitivity thresholds
	var snrThresh, minAbsDB, singleStrongSNR float64
	var reqBursts int
	var window time.Duration
	switch a.sensitivity {
	case "low":
		snrThresh = 16.0
		minAbsDB = -26.0
		singleStrongSNR = 99.0 // always require 2 bursts
		reqBursts = 2
		window = 3500 * time.Millisecond
	case "high":
		snrThresh = 10.5
		minAbsDB = -34.0
		singleStrongSNR = 10.5
		reqBursts = 1
		window = 4000 * time.Millisecond
	default: // medium
		snrThresh = 13.0
		minAbsDB = -30.0
		singleStrongSNR = 21.0
		reqBursts = 2
		window = 4000 * time.Millisecond
	}

	snr := frameDB - a.noiseFloorDB
	isBarkEnergy := snr >= snrThresh && frameDB >= minAbsDB && bandRatio >= 0.48

	if isBarkEnergy {
		if !a.inBurst {
			a.inBurst = true
			a.burstFrames = 1
			a.burstPeakDB = snr
		} else {
			a.burstFrames++
			if snr > a.burstPeakDB {
				a.burstPeakDB = snr
			}
			// If sound stays continuously loud > 520 ms (26 frames), it's speech/music/vacuum, not a bark
			if a.burstFrames > 26 {
				a.inBurst = false
				a.burstFrames = 0
				// Slowly adapt noise floor upward toward continuous loud background
				a.noiseFloorDB = 0.94*a.noiseFloorDB + 0.06*frameDB
			}
		}
		return false
	}

	// Quiet frame: update adaptive noise floor
	if frameDB < a.noiseFloorDB {
		a.noiseFloorDB = 0.90*a.noiseFloorDB + 0.10*frameDB
	} else {
		a.noiseFloorDB = 0.985*a.noiseFloorDB + 0.015*frameDB
	}
	if a.noiseFloorDB < -60.0 {
		a.noiseFloorDB = -60.0
	} else if a.noiseFloorDB > -18.0 {
		a.noiseFloorDB = -18.0
	}

	if !a.inBurst {
		return false
	}

	// Burst ended: validate bark duration (60 ms .. 480 ms = 3 .. 24 frames)
	frames := a.burstFrames
	peakSNR := a.burstPeakDB
	a.inBurst = false
	a.burstFrames = 0
	a.burstPeakDB = 0

	if frames < 3 || frames > 24 {
		return false
	}

	// Prune old bursts outside confirmation window
	kept := a.bursts[:0]
	for _, ts := range a.bursts {
		if now.Sub(ts) <= window {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	a.bursts = kept

	if len(a.bursts) >= reqBursts || peakSNR >= singleStrongSNR {
		a.bursts = nil
		return true
	}
	return false
}
