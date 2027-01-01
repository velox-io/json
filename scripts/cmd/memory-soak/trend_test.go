package main

import (
	"math"
	"math/rand/v2"
	"testing"
)

const mib = 1 << 20

// feed builds a series of n samples, one million operations apart.
func feed(n int, f func(i int) float64) *series {
	s := newSeries()
	for i := range n {
		s.add(float64(i)*1e6, f(i))
	}
	return s
}

func step(up bool) float64 {
	if up {
		return 70 * mib
	}
	return 50 * mib
}

func TestTrendShapes(t *testing.T) {
	const n, floor = 120, 4 * mib
	at := func(i int) float64 { return float64(i) / n }
	cases := []struct {
		name string
		n    int
		f    func(i int) float64
		want string
	}{
		{"too few samples", minPoints - 1, func(i int) float64 { return float64(i) * mib }, verdictInsufficient},
		{"flat", n, func(int) float64 { return 50 * mib }, verdictFlat},
		{"falling", n, func(i int) float64 { return 90*mib - at(i)*40*mib }, verdictFlat},
		{"warm-up only", n, func(i int) float64 { return min(at(i)/0.15, 1) * 200 * mib }, verdictFlat},
		{"even leak", n, func(i int) float64 { return 50*mib + at(i)*8*mib }, verdictGrowth},
		{"below the floor", n, func(i int) float64 { return 50*mib + at(i)*2*mib }, verdictFlat},
		{"cache fills by mid-run", n, func(i int) float64 { return min(at(i)/0.5, 1) * 60 * mib }, verdictHighWater},
		{"cache saturates exponentially", n, func(i int) float64 { return 60 * mib * (1 - math.Exp(-at(i)/0.15)) }, verdictHighWater},
		{"leak hidden behind a filling cache", n, func(i int) float64 { return min(at(i)/0.4, 1)*60*mib + at(i)*16*mib }, verdictGrowth},
		{"leak that starts late", n, func(i int) float64 { return max(at(i)-0.6, 0) * 100 * mib }, verdictGrowth},
		{"leak in steps", n, func(i int) float64 { return math.Floor(at(i)*20) * mib }, verdictGrowth},
		{"one early step", n, func(i int) float64 { return step(at(i) > 0.4) }, verdictHighWater},
		{"one late step", n, func(i int) float64 { return step(at(i) > 0.8) }, verdictInconclusive},
		{"one outlier", n, func(i int) float64 {
			if i == 80 {
				return 500 * mib
			}
			return 50 * mib
		}, verdictFlat},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := feed(c.n, c.f).judge(floor); got.Verdict != c.want {
				t.Errorf("verdict %s, want %s: %+v", got.Verdict, c.want, got)
			}
		})
	}
}

func TestTrendMeasuresSlopePerOperation(t *testing.T) {
	// Operations arrive unevenly, as they do on a shared machine.
	rng := rand.New(rand.NewPCG(1, 1))
	s, ops := newSeries(), 0.0
	for range 200 {
		ops += 1e5 + rng.Float64()*2e6
		s.add(ops, 50*mib+0.25*ops)
	}
	got := s.judge(4 * mib)
	if got.Verdict != verdictGrowth || math.Abs(got.SlopePerOp-0.25) > 0.005 {
		t.Fatalf("got %+v, want growth at 0.25 bytes per op", got)
	}
}

// The reported detection limit has to hold: a leak at the limit is found, and
// noise alone is not reported as one.
func TestTrendDetectionLimitUnderNoise(t *testing.T) {
	const trials, floor = 400, 4 * mib
	for _, n := range []int{60, 120, 360} {
		for _, noise := range []float64{0.2 * mib, 1 * mib, 3 * mib} {
			rng := rand.New(rand.NewPCG(uint64(n), uint64(noise)))
			found, falseAlarms := 0, 0
			for range trials {
				jitter := func(int) float64 { return 50*mib + rng.NormFloat64()*noise }
				clean := feed(n, jitter).judge(floor)
				if clean.Verdict == verdictGrowth {
					falseAlarms++
				}
				perOp := clean.DetectablePerOp
				leaky := feed(n, func(i int) float64 { return jitter(i) + float64(i)*1e6*perOp })
				if leaky.judge(floor).Verdict == verdictGrowth {
					found++
				}
			}
			t.Logf("n=%d noise=%.1f MiB: found %d/%d, false alarms %d", n, noise/mib, found, trials, falseAlarms)
			if found < trials*95/100 {
				t.Errorf("n=%d noise=%.1f MiB: found only %d of %d leaks at the limit", n, noise/mib, found, trials)
			}
			if falseAlarms > trials/100 {
				t.Errorf("n=%d noise=%.1f MiB: %d false alarms in %d runs", n, noise/mib, falseAlarms, trials)
			}
		}
	}
}

func TestSeriesStaysBoundedAndKeepsTheSlope(t *testing.T) {
	s := feed(10*maxPoints, func(i int) float64 { return float64(i) * 1e6 * 0.01 })
	if len(s.points) >= maxPoints || cap(s.points) != maxPoints {
		t.Fatalf("history grew to %d points, capacity %d", len(s.points), cap(s.points))
	}
	got := s.judge(4 * mib)
	if got.Verdict != verdictGrowth || math.Abs(got.SlopePerOp-0.01) > 1e-5 {
		t.Fatalf("got %+v, want growth at 0.01 bytes per op", got)
	}
}
