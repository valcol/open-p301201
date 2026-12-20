package hw

import (
	"math"
	"testing"
	"time"
)

func TestGenerateSpreadAngles(t *testing.T) {
	cases := []struct {
		start  float64
		offset int
		count  int
	}{
		{135, 45, 3},
		{135, 90, 5},
		{10, 45, 3},  // near left limit 0
		{260, 45, 3}, // near right limit 270
		{135, 20, 2},
	}
	for _, tc := range cases {
		lo := math.Max(0, tc.start-float64(tc.offset))
		hi := math.Min(270, tc.start+float64(tc.offset))
		for run := 0; run < 20; run++ {
			got := GenerateSpreadAngles(tc.start, tc.offset, tc.count)
			if len(got) != tc.count {
				t.Fatalf("len=%d want %d", len(got), tc.count)
			}
			for _, a := range got {
				if a < lo-0.5 || a > hi+0.5 || a < 0 || a > 270 {
					t.Fatalf("angle %.1f out of [%.1f, %.1f] (start=%.1f offset=%d)", a, lo, hi, tc.start, tc.offset)
				}
			}
			// Ensure at least two distinct angles across throws
			distinct := make(map[int]bool)
			for _, a := range got {
				distinct[int(math.Round(a))] = true
			}
			if len(distinct) < 2 {
				t.Fatalf("expected spread angles, got %v", got)
			}
		}
	}
}

func TestPickThrowDelay(t *testing.T) {
	if d := PickThrowDelay(0, 0); d != 0 {
		t.Fatalf("expected 0, got %v", d)
	}
	if d := PickThrowDelay(5, 5); d != 5*time.Second {
		t.Fatalf("expected 5s fixed, got %v", d)
	}
	if d := PickThrowDelay(8, 3); d != 8*time.Second {
		t.Fatalf("expected max<min to clamp to 8s, got %v", d)
	}
	if d := PickThrowDelay(50, 99); d != 30*time.Second {
		t.Fatalf("expected clamp to 30s, got %v", d)
	}
	seen := make(map[int64]bool)
	for i := 0; i < 40; i++ {
		d := PickThrowDelay(2, 6)
		if d < 2*time.Second || d > 6*time.Second {
			t.Fatalf("delay %v out of [2s, 6s]", d)
		}
		seen[d.Milliseconds()] = true
	}
	if len(seen) < 5 {
		t.Fatalf("expected random spread across [2s, 6s], only saw %d unique values", len(seen))
	}
}
