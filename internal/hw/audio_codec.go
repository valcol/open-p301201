package hw

import (
	"encoding/binary"
	"errors"
	"strings"
)

// linearToULaw encodes a 16-bit signed linear PCM sample to ITU-T G.711 mu-law.
func linearToULaw(sample int16) byte {
	const (
		bias = 0x84
		clip = 32635
	)
	sign := byte(0)
	s := int(sample)
	if s < 0 {
		sign = 0x80
		s = -s
	}
	if s > clip {
		s = clip
	}
	s += bias
	exp := byte(7)
	for expMask := 0x4000; exp > 0 && (s&expMask) == 0; exp-- {
		expMask >>= 1
	}
	mant := byte((s >> (exp + 3)) & 0x0f)
	return ^(sign | (exp << 4) | mant)
}

// uLawToLinear decodes an ITU-T G.711 mu-law byte to a 16-bit signed linear PCM sample.
func uLawToLinear(u byte) int16 {
	u = ^u
	sign := u & 0x80
	exp := (u >> 4) & 0x07
	mant := u & 0x0f
	sample := ((int(mant) << 3) + 0x84) << exp
	sample -= 0x84
	if sign != 0 {
		return int16(-sample)
	}
	return int16(sample)
}

// BuildULawWAV wraps raw 8kHz G.711 mu-law bytes into a standard compact RIFF/WAVE file (format=7, 8 KB/s).
func BuildULawWAV(ulaw []byte) []byte {
	dataLen := uint32(len(ulaw))
	// Standard 58-byte header for non-PCM WAV (fmt chunk 18 bytes + fact chunk 12 bytes + data chunk header 8 bytes)
	out := make([]byte, 0, 58+len(ulaw))
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, 50+dataLen)
	out = append(out, "WAVE"...)

	// fmt chunk (18 bytes)
	out = append(out, "fmt "...)
	out = binary.LittleEndian.AppendUint32(out, 18)
	out = binary.LittleEndian.AppendUint16(out, 7)    // WAVE_FORMAT_MULAW
	out = binary.LittleEndian.AppendUint16(out, 1)    // mono
	out = binary.LittleEndian.AppendUint32(out, 8000) // sample rate
	out = binary.LittleEndian.AppendUint32(out, 8000) // byte rate
	out = binary.LittleEndian.AppendUint16(out, 1)    // block align
	out = binary.LittleEndian.AppendUint16(out, 8)    // bits per sample
	out = binary.LittleEndian.AppendUint16(out, 0)    // cbSize

	// fact chunk (12 bytes)
	out = append(out, "fact"...)
	out = binary.LittleEndian.AppendUint32(out, 4)
	out = binary.LittleEndian.AppendUint32(out, dataLen)

	// data chunk
	out = append(out, "data"...)
	out = binary.LittleEndian.AppendUint32(out, dataLen)
	out = append(out, ulaw...)
	return out
}

// DecodeWAVToPCM16 extracts 8kHz S16LE PCM from either PCM16 (format=1) or G.711 mu-law (format=7) WAV.
func DecodeWAVToPCM16(data []byte) ([]byte, error) {
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		// Treat raw headerless buffer as S16LE PCM
		return data, nil
	}
	var audioFmt uint16 = 1
	var rawData []byte
	for i := 12; i+8 <= len(data); {
		ckID := string(data[i : i+4])
		ckSizeU := binary.LittleEndian.Uint32(data[i+4 : i+8])
		if ckSizeU > uint32(len(data)-i-8) {
			break
		}
		ckSize := int(ckSizeU)
		ck := data[i+8 : i+8+ckSize]
		switch ckID {
		case "fmt ":
			if len(ck) >= 2 {
				audioFmt = binary.LittleEndian.Uint16(ck[0:2])
			}
		case "data":
			rawData = ck
		}
		i += 8 + ckSize
		if ckSize%2 == 1 {
			i++
		}
	}
	if len(rawData) == 0 {
		return nil, errors.New("empty WAV data chunk")
	}
	switch audioFmt {
	case 1: // PCM S16LE
		return rawData, nil
	case 7: // G.711 mu-law -> expand to S16LE
		pcm := make([]byte, len(rawData)*2)
		for idx, u := range rawData {
			binary.LittleEndian.PutUint16(pcm[idx*2:idx*2+2], uint16(uLawToLinear(u)))
		}
		return pcm, nil
	default:
		return nil, errors.New("unsupported WAV format (need PCM16 or mu-law)")
	}
}

// TranscodeWAVToCompactULaw validates an incoming WAV (PCM16 or mu-law, 8kHz) and compacts it to mu-law WAV (max 10s = 80 KB).
func TranscodeWAVToCompactULaw(data []byte) ([]byte, error) {
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("invalid WAV file (missing RIFF/WAVE header)")
	}
	pcm, err := DecodeWAVToPCM16(data)
	if err != nil {
		return nil, err
	}
	const maxSamples = 8000 * 10 // 10 seconds max -> 80 KB stored!
	nSamples := len(pcm) / 2
	if nSamples < 800 {
		return nil, errors.New("sound too short (< 0.1s)")
	}
	if nSamples > maxSamples {
		nSamples = maxSamples
	}
	ulaw := make([]byte, nSamples)
	for i := 0; i < nSamples; i++ {
		s := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
		ulaw[i] = linearToULaw(s)
	}
	return BuildULawWAV(ulaw), nil
}

// SanitizeSoundName normalizes a user-provided sound filename to [a-z0-9_-]+.wav (max 32 chars).
func SanitizeSoundName(name string) string {
	name = strings.TrimSpace(strings.ToLower(name))
	if idx := strings.LastIndexAny(name, "/\\"); idx >= 0 {
		name = name[idx+1:]
	}
	// Strip known audio extension
	for _, ext := range []string{".wav", ".mp3", ".m4a", ".ogg", ".webm", ".flac"} {
		name = strings.TrimSuffix(name, ext)
	}
	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < 28; i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else if c == ' ' || c == '.' {
			b.WriteByte('_')
		}
	}
	clean := strings.Trim(b.String(), "_-")
	if clean == "" {
		clean = "custom"
	}
	// Avoid clashing with built-in system or procedural filenames
	switch clean {
	case "speak_default", "reset", "scan", "succ":
		clean += "_custom"
	default:
		if IsBuiltinSound(clean + ".wav") {
			clean += "_custom"
		}
	}
	return clean + ".wav"
}
