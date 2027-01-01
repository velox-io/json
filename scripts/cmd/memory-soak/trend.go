package main

import (
	"cmp"
	"math"
	"slices"
)

// A bounded cache fills and stops. A leak keeps rising at an even rate. The
// verdict separates the two by looking at slope against operations, not at a
// difference between two instants: operations stay comparable when other load
// on the machine changes the throughput.
const (
	// maxPoints bounds the history. A full history halves itself by averaging
	// neighbors, so a run of any length costs the same memory.
	maxPoints = 512
	// trendBlocks medians summarize a window. Medians shrug off single
	// outliers, and eight of them are enough for a rank test.
	trendBlocks = 8
	// minPoints leaves two points per block once warm-up is dropped.
	minPoints = 20
	// minRank is the smallest Kendall S over eight blocks accepted as rising.
	// Exchangeable noise reaches it with probability 0.007.
	minRank = 20
	// minTailRatio is the share of the window's slope its second half must
	// keep. An even leak keeps 1, a filled cache 0.
	minTailRatio = 0.5
	// noiseFactor times the standard error of a block median is the rise the
	// rank and tail tests need to see an even leak reliably.
	noiseFactor = 14
	// floorMargin is the overshoot over the floor that makes detection
	// reliable: a rise of exactly the floor is found only half of the time.
	floorMargin = 1.25
)

type point struct{ ops, value float64 }

// series is the bounded history of one metric at quiescent samples.
type series struct {
	points  []point
	stride  int // raw samples averaged into one point
	pending point
	pendN   int
	samples int
}

func newSeries() *series { return &series{points: make([]point, 0, maxPoints), stride: 1} }

func (s *series) add(ops, value float64) {
	s.samples++
	s.pending.ops += ops
	s.pending.value += value
	s.pendN++
	if s.pendN < s.stride {
		return
	}
	n := float64(s.pendN)
	s.points = append(s.points, point{s.pending.ops / n, s.pending.value / n})
	s.pending, s.pendN = point{}, 0
	if len(s.points) < maxPoints {
		return
	}
	for i := range maxPoints / 2 {
		a, b := s.points[2*i], s.points[2*i+1]
		s.points[i] = point{(a.ops + b.ops) / 2, (a.value + b.value) / 2}
	}
	s.points = s.points[:maxPoints/2]
	s.stride *= 2
}

const (
	verdictInsufficient = "insufficient_samples"
	verdictFlat         = "flat"
	verdictHighWater    = "high_water"   // rose, then stopped: a cache filling
	verdictInconclusive = "inconclusive" // rose late or unevenly: run longer
	verdictGrowth       = "growth"
)

// trend is the judgment over one series. Rise and Slope come from the window
// that decided the verdict.
type trend struct {
	Verdict    string  `json:"verdict"`
	Baseline   float64 `json:"baseline"`
	Latest     float64 `json:"latest"`
	WindowOps  float64 `json:"window_ops"`
	Rise       float64 `json:"rise"`
	SlopePerOp float64 `json:"slope_per_op"`
	// RecentRise is the rise over the last half of the window.
	RecentRise float64 `json:"recent_rise"`
	Noise      float64 `json:"noise"`
	// DetectablePerOp is the smallest even leak per operation this run would
	// have reported reliably, given its operations and its noise.
	DetectablePerOp float64 `json:"detectable_per_op"`
}

// judge drops the first fifth as warm-up and tests the rest twice: as a whole
// for the best sensitivity, and its last half alone so that a cache filling
// early cannot hide a leak behind it.
func (s *series) judge(floor float64) trend {
	if len(s.points) < minPoints {
		return trend{Verdict: verdictInsufficient}
	}
	window := s.points[len(s.points)/5:]
	full := measure(window)
	half := measure(window[len(window)/2:])
	t := trend{
		Baseline: full.first, Latest: full.last, WindowOps: full.span,
		Rise: full.rise, SlopePerOp: full.rise / full.span, RecentRise: half.rise, Noise: full.noise,
		DetectablePerOp: max(floor*floorMargin, noiseFactor*full.blockError) / full.span,
	}
	switch {
	case full.sustained(floor):
		t.Verdict = verdictGrowth
	case half.sustained(floor):
		t.Verdict = verdictGrowth
		t.Rise, t.SlopePerOp, t.WindowOps = half.rise, half.rise/half.span, half.span
	case max(half.rise, half.last-half.first) >= floor:
		t.Verdict = verdictInconclusive
	// A single step has a zero median slope, so the end points count too.
	case max(full.rise, full.last-full.first) >= floor:
		t.Verdict = verdictHighWater
	default:
		t.Verdict = verdictFlat
	}
	return t
}

type measurement struct {
	first, last, span float64
	rise              float64
	tailRatio         float64
	rank              int
	noise, blockError float64
}

func (m measurement) sustained(floor float64) bool {
	return m.rise >= floor && m.rank >= minRank && m.tailRatio >= minTailRatio
}

func measure(p []point) measurement {
	var blocks [trendBlocks]point
	for i := range blocks {
		part := p[i*len(p)/trendBlocks : (i+1)*len(p)/trendBlocks]
		values := make([]float64, len(part))
		for j, q := range part {
			blocks[i].ops += q.ops / float64(len(part))
			values[j] = q.value
		}
		blocks[i].value = median(values)
	}
	m := measurement{
		first: blocks[0].value, last: blocks[trendBlocks-1].value,
		span: p[len(p)-1].ops - p[0].ops,
	}
	slope := medianSlope(blocks[:])
	m.rise = slope * m.span
	if slope > 0 {
		m.tailRatio = medianSlope(blocks[trendBlocks/2:]) / slope
	}
	for i, b := range blocks {
		for _, earlier := range blocks[:i] {
			m.rank += cmp.Compare(b.value, earlier.value)
		}
	}
	// Neighbor differences cancel both a slope and rare steps, so they give
	// the sample noise without a model of the trend. 0.6745 turns a median
	// absolute deviation into a standard deviation, sqrt2 undoes the pairing,
	// and 1.2533 is the efficiency loss of a median over a mean.
	diffs := make([]float64, len(p)-1)
	for i := range diffs {
		diffs[i] = math.Abs(p[i+1].value - p[i].value)
	}
	m.noise = median(diffs) / 0.6745 / math.Sqrt2
	m.blockError = 1.2533 * m.noise / math.Sqrt(float64(len(p))/trendBlocks)
	return m
}

// medianSlope is the Theil-Sen estimator.
func medianSlope(p []point) float64 {
	slopes := make([]float64, 0, len(p)*(len(p)-1)/2)
	for i := range p {
		for j := range i {
			if d := p[i].ops - p[j].ops; d > 0 {
				slopes = append(slopes, (p[i].value-p[j].value)/d)
			}
		}
	}
	return median(slopes)
}

// median reorders v.
func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}
