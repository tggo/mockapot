package stub

import (
	"math"
	"sort"
	"testing"
)

// lognormal(median 100, sigma 0.5): the sample median and p99 must match
// the formula, median and median*e^(2.326*sigma) ≈ 320 ms.
func TestLognormalDraws(t *testing.T) {
	d := &Delay{Type: "lognormal", Median: 100, Sigma: 0.5}
	const n = 20000
	v := make([]float64, n)
	for i := range v {
		v[i] = d.draw()
	}
	sort.Float64s(v)
	med, p99 := v[n/2], v[n*99/100]
	wantP99 := 100 * math.Exp(2.3263*0.5)
	if math.Abs(med-100)/100 > 0.05 || math.Abs(p99-wantP99)/wantP99 > 0.05 {
		t.Fatalf("median %.1f (want 100), p99 %.1f (want %.1f)", med, p99, wantP99)
	}
	capped := &Delay{Type: "lognormal", Median: 100, Sigma: 2, MaxValue: 250}
	for range 2000 {
		if x := capped.draw(); x > 250 {
			t.Fatalf("maxValue ignored: %v", x)
		}
	}
}
