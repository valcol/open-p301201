package hw

import (
	"encoding/binary"
	"math"
	"path/filepath"
	"strings"
)

const builtinSampleRate = 8000

// builtinSoundList holds the 6 original royalty-free (MIT) procedural pet call sounds.
var builtinSoundList = []string{
	"cat_chirp.wav",
	"dinner_bell.wav",
	"happy_jingle.wav",
	"recall_whistle.wav",
	"training_clicker.wav",
	"treat_chime.wav",
}

// BuiltinSoundNames returns a copy of all built-in royalty-free call sound filenames.
func BuiltinSoundNames() []string {
	out := make([]string, len(builtinSoundList))
	copy(out, builtinSoundList)
	return out
}

// IsBuiltinSound reports whether name matches one of the built-in procedural call sounds.
func IsBuiltinSound(name string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	for _, s := range builtinSoundList {
		if s == base {
			return true
		}
	}
	return false
}

// SynthesizeBuiltinPCM16 synthesizes an 8 kHz mono 16-bit LE PCM buffer for a built-in sound.
func SynthesizeBuiltinPCM16(name string) ([]byte, bool) {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	var buf []float64
	switch base {
	case "treat_chime.wav":
		buf = synthTreatChime()
	case "dinner_bell.wav":
		buf = synthDinnerBell()
	case "cat_chirp.wav":
		buf = synthCatChirp()
	case "training_clicker.wav":
		buf = synthTrainingClicker()
	case "recall_whistle.wav":
		buf = synthRecallWhistle()
	case "happy_jingle.wav":
		buf = synthHappyJingle()
	default:
		return nil, false
	}
	return finalizePCM16(buf), true
}

// lcg provides deterministic pseudo-random noise in [-1, 1] with zero imports.
type lcg struct {
	state uint32
}

func (r *lcg) next() float64 {
	r.state = r.state*1664525 + 1013904223
	return float64(int32(r.state)) / float64(1<<31)
}

func addBellNote(buf []float64, startSec, durSec, freqHz, amp, attackSec, decayRate float64, partials [][2]float64) {
	start := int(startSec * builtinSampleRate)
	n := int(durSec * builtinSampleRate)
	if start < 0 {
		start = 0
	}
	end := start + n
	if end > len(buf) {
		end = len(buf)
	}
	fadeOut := int(0.03 * builtinSampleRate)
	for i := start; i < end; i++ {
		t := float64(i-start) / builtinSampleRate
		env := math.Exp(-decayRate * t)
		if t < attackSec && attackSec > 0 {
			env *= 0.5 * (1.0 - math.Cos(math.Pi*t/attackSec))
		}
		if rem := end - i; rem < fadeOut && fadeOut > 0 {
			env *= float64(rem) / float64(fadeOut)
		}
		var sample float64
		for _, p := range partials {
			pf := freqHz * p[0]
			if pf >= 3700 { // stay well below 4000 Hz Nyquist to prevent aliasing
				continue
			}
			// Higher partials decay slightly faster for a warmer acoustic tone
			pEnv := math.Exp(-decayRate * (p[0] - 1.0) * 0.45 * t)
			sample += p[1] * pEnv * math.Sin(2.0*math.Pi*pf*t)
		}
		buf[i] += amp * env * sample
	}
}

func addGlideTone(buf []float64, startSec, durSec, f0, f1, amp, vibHz, vibDepth, breathAmp float64, rng *lcg) {
	start := int(startSec * builtinSampleRate)
	n := int(durSec * builtinSampleRate)
	if start < 0 {
		start = 0
	}
	end := start + n
	if end > len(buf) {
		end = len(buf)
	}
	phase := 0.0
	phase2 := 0.0
	lpNoise := 0.0
	att := 0.025
	rel := 0.045
	for i := start; i < end; i++ {
		t := float64(i-start) / builtinSampleRate
		u := t / durSec
		// Smooth S-curve pitch glide
		sCurve := 0.5 - 0.5*math.Cos(math.Pi*u)
		freq := f0 + (f1-f0)*sCurve
		if vibHz > 0 && vibDepth > 0 {
			freq += vibDepth * math.Sin(2.0*math.Pi*vibHz*t)
		}
		if freq > 3600 {
			freq = 3600
		}
		phase += 2.0 * math.Pi * freq / builtinSampleRate
		phase2 += 4.0 * math.Pi * freq / builtinSampleRate

		env := 1.0
		if t < att {
			env = 0.5 * (1.0 - math.Cos(math.Pi*t/att))
		} else if t > durSec-rel {
			r := (durSec - t) / rel
			if r < 0 {
				r = 0
			}
			env = 0.5 * (1.0 - math.Cos(math.Pi*r))
		}

		sig := math.Sin(phase)
		if freq*2 < 3700 {
			sig += 0.16 * math.Sin(phase2)
		}
		if breathAmp > 0 && rng != nil {
			// Soft single-pole low-pass filtered breathiness
			lpNoise = 0.65*lpNoise + 0.35*rng.next()
			sig += breathAmp * lpNoise
		}
		buf[i] += amp * env * sig
	}
}

// treat_chime.wav: Warm ascending 4-note marimba/chime (C5 -> E5 -> G5 -> C6)
func synthTreatChime() []float64 {
	buf := make([]float64, int(1.15*builtinSampleRate))
	partials := [][2]float64{{1.0, 1.0}, {2.0, 0.32}, {3.0, 0.12}}
	notes := []struct {
		start, dur, freq, amp, decay float64
	}{
		{0.02, 0.38, 523.25, 0.85, 6.0}, // C5
		{0.16, 0.38, 659.25, 0.90, 5.8}, // E5
		{0.30, 0.42, 783.99, 0.95, 5.4}, // G5
		{0.44, 0.68, 1046.50, 1.0, 4.2}, // C6
	}
	for _, nt := range notes {
		addBellNote(buf, nt.start, nt.dur, nt.freq, nt.amp, 0.008, nt.decay, partials)
	}
	return buf
}

// dinner_bell.wav: Classic bright service/dinner bell double-ring ("ding-ding!")
func synthDinnerBell() []float64 {
	buf := make([]float64, int(1.25*builtinSampleRate))
	// Metallic bell inharmonic partials (kept below 3700 Hz)
	partials := [][2]float64{{1.0, 1.0}, {2.0, 0.48}, {2.76, 0.30}, {3.40, 0.16}}
	addBellNote(buf, 0.03, 0.55, 1046.50, 0.95, 0.003, 4.8, partials)
	addBellNote(buf, 0.34, 0.88, 1046.50, 1.00, 0.003, 3.6, partials)
	return buf
}

// cat_chirp.wav: Playful cat-friendly double rising trill / bird chirp
func synthCatChirp() []float64 {
	buf := make([]float64, int(0.95*builtinSampleRate))
	rng := &lcg{state: 0x13579BDF}
	// First short curious upward trill
	addGlideTone(buf, 0.04, 0.24, 1300, 2350, 0.90, 28.0, 95.0, 0.04, rng)
	// Brief playful dip + higher second chirp
	addGlideTone(buf, 0.38, 0.28, 1450, 2650, 1.00, 30.0, 110.0, 0.04, rng)
	// Tiny gentle closing chirp
	addGlideTone(buf, 0.72, 0.16, 1850, 2400, 0.72, 24.0, 60.0, 0.03, rng)
	return buf
}

// training_clicker.wav: Crisp positive-reinforcement pet training clicker ("click-clack!")
func synthTrainingClicker() []float64 {
	buf := make([]float64, int(0.55*builtinSampleRate))
	rng := &lcg{state: 0x2468ACE1}
	addSnap := func(startSec, f1, f2, amp float64) {
		start := int(startSec * builtinSampleRate)
		n := int(0.045 * builtinSampleRate)
		for i := 0; i < n && start+i < len(buf); i++ {
			t := float64(i) / builtinSampleRate
			envTone := math.Exp(-145.0 * t)
			envNoise := math.Exp(-260.0 * t)
			att := 1.0
			if i < 4 {
				att = float64(i) / 4.0
			}
			sig := 0.55*envTone*math.Sin(2*math.Pi*f1*t) +
				0.35*envTone*math.Sin(2*math.Pi*f2*t) +
				0.45*envNoise*rng.next()
			buf[start+i] += amp * att * sig
		}
	}
	// First click-clack
	addSnap(0.05, 1950, 3150, 1.00)
	addSnap(0.095, 1650, 2750, 0.80)
	// Second click-clack (clear double cue)
	addSnap(0.28, 1950, 3150, 1.00)
	addSnap(0.325, 1650, 2750, 0.80)
	return buf
}

// recall_whistle.wav: Friendly two-tone recall whistle
func synthRecallWhistle() []float64 {
	buf := make([]float64, int(1.00*builtinSampleRate))
	rng := &lcg{state: 0xC0FFEE42}
	// Rising call
	addGlideTone(buf, 0.04, 0.34, 1420, 2120, 0.92, 6.5, 22.0, 0.08, rng)
	// Bright answering rise-and-hold
	addGlideTone(buf, 0.48, 0.44, 1750, 2320, 1.00, 6.0, 25.0, 0.08, rng)
	return buf
}

// happy_jingle.wav: Cheerful 5-note music-box melody (G5 -> A5 -> B5 -> D6 -> G6)
func synthHappyJingle() []float64 {
	buf := make([]float64, int(1.35*builtinSampleRate))
	partials := [][2]float64{{1.0, 1.0}, {2.0, 0.28}, {3.0, 0.10}}
	notes := []struct {
		start, dur, freq, amp, decay float64
	}{
		{0.02, 0.30, 783.99, 0.85, 6.5},  // G5
		{0.17, 0.30, 880.00, 0.88, 6.5},  // A5
		{0.32, 0.32, 987.77, 0.92, 6.2},  // B5
		{0.48, 0.36, 1174.66, 0.95, 5.5}, // D6
		{0.66, 0.65, 1567.98, 1.00, 4.0}, // G6
	}
	for _, nt := range notes {
		addBellNote(buf, nt.start, nt.dur, nt.freq, nt.amp, 0.006, nt.decay, partials)
	}
	return buf
}

func finalizePCM16(buf []float64) []byte {
	n := len(buf)
	if n == 0 {
		return nil
	}
	// Edge fade-in (5 ms) and fade-out (10 ms) to guarantee zero speaker click/pop
	fadeIn := int(0.005 * builtinSampleRate)
	fadeOut := int(0.010 * builtinSampleRate)
	for i := 0; i < fadeIn && i < n; i++ {
		buf[i] *= float64(i) / float64(fadeIn)
	}
	for i := 0; i < fadeOut && i < n; i++ {
		buf[n-1-i] *= float64(i) / float64(fadeOut)
	}

	// Normalize peak to -1.4 dBFS (0.85) with gentle tanh warmth
	peak := 0.0
	for _, s := range buf {
		if a := math.Abs(s); a > peak {
			peak = a
		}
	}
	scale := 1.0
	if peak > 1e-6 {
		scale = 0.85 / peak
	}
	normTanh := math.Tanh(1.1)

	pcm := make([]byte, n*2)
	for i, s := range buf {
		v := math.Tanh(1.1*s*scale) / normTanh
		if v > 0.98 {
			v = 0.98
		} else if v < -0.98 {
			v = -0.98
		}
		sample := int16(math.Round(v * 32767.0))
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(sample))
	}
	return pcm
}
