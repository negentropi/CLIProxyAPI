package insights

import (
	"math"
	"sort"
	"time"
)

const (
	// learnSpan is how far back the learned prediction looks.
	learnSpan = 28 * 24 * time.Hour
	// learnHalfLife makes a week-old hour count half as much as one from now,
	// so the prediction follows a usage trend instead of a flat month average.
	learnHalfLife = 7 * 24 * time.Hour
	// minDaysPerKind is how many weekdays (or weekend days) of history a split
	// profile needs; with fewer, both kinds share one hour-of-day profile.
	minDaysPerKind = 3
	// The shaded range runs from a quiet day (10th percentile) to a busy day
	// (90th) of the learned span, once it holds minRangeDays whole days.
	rangeLowQuantile  = 0.1
	rangeHighQuantile = 0.9
	minRangeDays      = 5
	// learnStep is the resolution of the learned simulation.
	learnStep = 5 * time.Minute
)

// poolDemand is what the operator uses, learned from the whole pool rather
// than from each account: which account serves a request is the router's
// choice, so per-account history would predict that an idle account stays
// idle after the busy one runs out. Rates are pool percent per hour (plan
// weights applied), for each hour of the day, weekdays and weekends apart
// when the history has enough of both. Low and High scale the profile to the
// quietest and busiest of the recent whole weeks.
type poolDemand struct {
	rate      [2][24]float64
	split     bool
	low, high float64
}

func isWeekend(t time.Time) int {
	if d := t.Weekday(); d == time.Saturday || d == time.Sunday {
		return 1
	}
	return 0
}

func (d poolDemand) at(t time.Time) float64 {
	kind := 0
	if d.split {
		kind = isWeekend(t)
	}
	return d.rate[kind][t.Hour()]
}

// learnPoolDemand averages the pool's drain in every whole hour of the last
// learnSpan, recent hours weighted more. An hour counts only accounts that had
// readings by then; hours before any reading are unknown, not idle.
func learnPoolDemand(models []*accountModel, now time.Time) (poolDemand, int) {
	first := now
	for _, m := range models {
		if m.obs[0].T.Before(first) {
			first = m.obs[0].T
		}
	}
	start := now.Add(-learnSpan)
	if first.After(start) {
		start = first
	}
	start = start.Truncate(time.Hour)
	if start.Before(first) {
		start = start.Add(time.Hour)
	}
	type hour struct {
		t     time.Time
		drain float64
	}
	var hours []hour
	var sum, weight [2][24]float64
	var pooledSum, pooledWeight [24]float64
	days := [2]map[string]bool{{}, {}}
	for h := start; !h.Add(time.Hour).After(now); h = h.Add(time.Hour) {
		drain := 0.0
		for _, m := range models {
			if !m.obs[0].T.After(h) {
				drain += m.drainOver(h, h.Add(time.Hour)) * m.weight
			}
		}
		hours = append(hours, hour{h, drain})
		w := math.Pow(0.5, now.Sub(h).Hours()/learnHalfLife.Hours())
		kind, hr := isWeekend(h), h.Hour()
		sum[kind][hr] += drain * w
		weight[kind][hr] += w
		pooledSum[hr] += drain * w
		pooledWeight[hr] += w
		days[kind][h.Format(time.DateOnly)] = true
	}
	d := poolDemand{low: 1, high: 1}
	d.split = len(days[0]) >= minDaysPerKind && len(days[1]) >= minDaysPerKind
	for kind := range 2 {
		for hr := range 24 {
			s, w := pooledSum[hr], pooledWeight[hr]
			if d.split {
				s, w = sum[kind][hr], weight[kind][hr]
			}
			if w > 0 {
				d.rate[kind][hr] = s / w
			}
		}
	}
	// The range: how busy a quiet and a busy day are against the profile.
	// Usage comes in bursts, so whole days are compared, not weeks.
	var ratios []float64
	for end := len(hours); end-24 >= 0; end -= 24 {
		actual, expected := 0.0, 0.0
		for _, h := range hours[end-24 : end] {
			actual += h.drain
			expected += d.at(h.t)
		}
		if expected > 0 {
			ratios = append(ratios, actual/expected)
		}
	}
	if len(ratios) >= minRangeDays {
		sort.Float64s(ratios)
		d.low = ratios[int(rangeLowQuantile*float64(len(ratios)-1))]
		d.high = ratios[int(math.Ceil(rangeHighQuantile*float64(len(ratios)-1)))]
	}
	return d, int(now.Sub(start).Hours() / 24)
}

// learnedPoint is the simulated pool at one step.
type learnedPoint struct {
	t                time.Time
	remaining, drain float64
}

// simulateDemand plays demand (times scale) forward from now to end like the
// round-robin router: each step's demand is shared equally by the accounts
// that still have quota, an account that runs out passes its share on, and
// every account refills to 100% at its resets.
func simulateDemand(models []*accountModel, d poolDemand, scale float64, now, end time.Time) []learnedPoint {
	left := make([]float64, len(models))
	resets := make([]time.Time, len(models))
	for i, m := range models {
		left[i], resets[i] = m.r0, m.reset
	}
	var out []learnedPoint
	for t := now; ; t = t.Add(learnStep) {
		for i, m := range models {
			for !resets[i].IsZero() && !resets[i].After(t) {
				left[i] = 100
				if m.period > 0 {
					resets[i] = resets[i].Add(m.period)
				} else {
					resets[i] = time.Time{}
				}
			}
		}
		pool := 0.0
		for i, m := range models {
			pool += left[i] * m.weight
		}
		want := d.at(t) * scale
		if pool <= 0 {
			want = 0
		}
		out = append(out, learnedPoint{t: t, remaining: pool, drain: want})
		if !t.Before(end) {
			return out
		}
		// Share this step's demand, in pool percent, across accounts with quota.
		need := want * learnStep.Hours()
		for need > 1e-9 {
			var open []int
			for i := range models {
				if left[i] > 0 {
					open = append(open, i)
				}
			}
			if len(open) == 0 {
				break
			}
			share := need / float64(len(open))
			need = 0
			for _, i := range open {
				take := math.Min(share, left[i]*models[i].weight)
				left[i] -= take / models[i].weight
				need += share - take
			}
		}
	}
}

// learnedAt is the simulated point held at t.
func learnedAt(path []learnedPoint, t time.Time) learnedPoint {
	i := sort.Search(len(path), func(i int) bool { return path[i].t.After(t) }) - 1
	return path[max(i, 0)]
}
