package hw

import (
	"encoding/binary"
	"math"
	"time"

	"open-p301201/internal/csprng"
)

// PickThrowDelay returns a duration between minSec and maxSec seconds (clamped to 0..30s).
// Uses uint32 modulo for 32-bit MIPS safety.
func PickThrowDelay(minSec, maxSec int) time.Duration {
	if minSec < 0 {
		minSec = 0
	} else if minSec > 30 {
		minSec = 30
	}
	if maxSec < minSec {
		maxSec = minSec
	} else if maxSec > 30 {
		maxSec = 30
	}
	if maxSec == 0 {
		return 0
	}
	if minSec == maxSec {
		return time.Duration(minSec) * time.Second
	}
	spanMs := uint32((maxSec - minSec) * 1000)
	var rb [4]byte
	_ = csprng.Read(rb[:])
	extraMs := binary.LittleEndian.Uint32(rb[:]) % (spanMs + 1)
	return time.Duration(minSec)*time.Second + time.Duration(extraMs)*time.Millisecond
}

// GenerateSpreadAngles returns count well-spaced random PTZ target angles inside
// [max(0, startDeg-maxOffset), min(270, startDeg+maxOffset)] for multi-treat throws.
func GenerateSpreadAngles(startDeg float64, maxOffset, count int) []float64 {
	if count <= 0 {
		return nil
	}
	if startDeg < 0 {
		startDeg = 0
	} else if startDeg > 270 {
		startDeg = 270
	}
	if maxOffset < 5 {
		maxOffset = 5
	} else if maxOffset > 135 {
		maxOffset = 135
	}
	if count == 1 {
		return []float64{math.Round(startDeg)}
	}

	lo := math.Max(0, startDeg-float64(maxOffset))
	hi := math.Min(270, startDeg+float64(maxOffset))
	span := hi - lo
	if span < 5 {
		out := make([]float64, count)
		for i := range out {
			out[i] = math.Round(startDeg)
		}
		return out
	}

	// Divide [lo, hi] into count sub-buckets, pick a random angle inside each bucket,
	// then Fisher-Yates shuffle so throws spread nicely across the range in random order.
	bucket := span / float64(count)
	angles := make([]float64, count)
	var rb [4]byte
	randUnit := func() float64 {
		_ = csprng.Read(rb[:])
		return float64(binary.LittleEndian.Uint32(rb[:])) / float64(math.MaxUint32)
	}
	for i := 0; i < count; i++ {
		bLo := lo + float64(i)*bucket
		// Keep a small 15% inner margin when buckets are wide so adjacent buckets don't collide
		margin := bucket * 0.15
		pos := bLo + margin + randUnit()*(bucket-2*margin)
		angles[i] = math.Round(math.Max(0, math.Min(270, pos)))
	}
	for i := count - 1; i > 0; i-- {
		_ = csprng.Read(rb[:])
		j := int(binary.LittleEndian.Uint32(rb[:]) % uint32(i+1))
		angles[i], angles[j] = angles[j], angles[i]
	}
	return angles
}
