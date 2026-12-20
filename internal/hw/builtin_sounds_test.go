package hw

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestBuiltinSoundsSynthesis(t *testing.T) {
	names := BuiltinSoundNames()
	if len(names) != 6 {
		t.Fatalf("expected 6 built-in sounds, got %d", len(names))
	}

	for _, name := range names {
		if !IsBuiltinSound(name) {
			t.Errorf("IsBuiltinSound(%q) = false, want true", name)
		}
		pcm, ok := SynthesizeBuiltinPCM16(name)
		if !ok {
			t.Fatalf("SynthesizeBuiltinPCM16(%q) failed", name)
		}
		if len(pcm)%2 != 0 {
			t.Fatalf("%s: odd PCM byte length %d", name, len(pcm))
		}
		nSamples := len(pcm) / 2
		durSec := float64(nSamples) / float64(builtinSampleRate)
		if durSec < 0.4 || durSec > 1.6 {
			t.Errorf("%s: unexpected duration %.2fs", name, durSec)
		}

		// Verify audio energy, peak bounds, and zero-crossing edges
		var sumSq float64
		var peak int16
		first := int16(binary.LittleEndian.Uint16(pcm[0:2]))
		last := int16(binary.LittleEndian.Uint16(pcm[len(pcm)-2:]))
		for i := 0; i < nSamples; i++ {
			s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			if s < 0 {
				if -s > peak {
					peak = -s
				}
			} else if s > peak {
				peak = s
			}
			f := float64(s) / 32768.0
			sumSq += f * f
		}
		rms := math.Sqrt(sumSq / float64(nSamples))
		if rms < 0.02 || rms > 0.70 {
			t.Errorf("%s: RMS %.4f out of expected range [0.02, 0.70]", name, rms)
		}
		if peak < 18000 || peak > 32500 {
			t.Errorf("%s: peak %d out of expected range [18000, 32500]", name, peak)
		}
		if first != 0 || last != 0 {
			t.Errorf("%s: expected zero-crossing edges, got first=%d last=%d", name, first, last)
		}

		// Verify u-law WAV transcode roundtrip works cleanly
		ulaw := make([]byte, nSamples)
		for i := 0; i < nSamples; i++ {
			s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			ulaw[i] = linearToULaw(s)
		}
		wav := BuildULawWAV(ulaw)
		decoded, err := DecodeWAVToPCM16(wav)
		if err != nil || len(decoded) != len(pcm) {
			t.Errorf("%s: WAV roundtrip failed: err=%v len=%d/%d", name, err, len(decoded), len(pcm))
		}
	}

	if _, ok := SynthesizeBuiltinPCM16("nonexistent.wav"); ok {
		t.Error("expected unknown sound to return ok=false")
	}
	// Verify SanitizeSoundName protects built-in names from user upload clashes
	if got := SanitizeSoundName("treat_chime.wav"); got == "treat_chime.wav" {
		t.Errorf("expected SanitizeSoundName to avoid clashing with built-in name, got %q", got)
	}
}
