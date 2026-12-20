package hw

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestULawRoundTripAndCompactWAV(t *testing.T) {
	// Build 1 second of 440Hz sine wave in PCM16 WAV (16 KB raw)
	const n = 8000
	pcm := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := int16(16000 * math.Sin(2*math.Pi*440*float64(i)/8000))
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(v))
	}
	wav := make([]byte, 44+len(pcm))
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(36+len(pcm)))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], 8000)
	binary.LittleEndian.PutUint32(wav[28:32], 16000)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(len(pcm)))
	copy(wav[44:], pcm)

	compact, err := TranscodeWAVToCompactULaw(wav)
	if err != nil {
		t.Fatalf("TranscodeWAVToCompactULaw: %v", err)
	}
	if len(compact) != 58+n {
		t.Fatalf("expected compact size %d, got %d", 58+n, len(compact))
	}
	decoded, err := DecodeWAVToPCM16(compact)
	if err != nil {
		t.Fatalf("DecodeWAVToPCM16: %v", err)
	}
	if len(decoded) != n*2 {
		t.Fatalf("expected decoded len %d, got %d", n*2, len(decoded))
	}
}

func TestSanitizeSoundName(t *testing.T) {
	if got := SanitizeSoundName("../../Mon Chat!.mp3"); got != "mon_chat.wav" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeSoundName("speak_default.wav"); got != "speak_default_custom.wav" {
		t.Fatalf("got %q", got)
	}
}
