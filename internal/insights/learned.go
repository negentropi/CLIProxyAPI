package insights

import (
	"math"
	"sort"
	"time"
)

const (
	// learnSpan is how far back the learned prediction looks for usage habits.
	learnSpan = 28 * 24 * time.Hour
	// minDaysPerKind is how many weekdays (or weekend days) of history a split
	// profile needs; with fewer, both kinds share one hour-of-day profile.
	minDaysPerKind = 3
)

// usageProfile is an account's learned burn: the mean drain, in percent per
// hour, for each hour of the day, kept apart for weekdays and weekends when
// the history has enough of both. Hours are local to the server's clock.
type usageProfile struct {
	rate  [2][24]float64 // [weekend][hour]
	split bool
}

func isWeekend(t time.Time) int {
	if d := t.Weekday(); d == time.Saturday || d == time.Sunday {
		return 1
	}
	return 0
}

func (p usageProfile) at(t time.Time) float64 {
	kind := 0
	if p.split {
		kind = isWeekend(t)
	}
	return p.rate[kind][t.Hour()]
}

// learnProfile averages the drain of every whole hour the account has
// readings for, over the last learnSpan. Hours before its first reading are
// unknown, not idle, so they are left out.
func (a *accountModel) learnProfile() usageProfile {
	start := a.now.Add(-learnSpan)
	if first := a.obs[0].T; first.After(start) {
		start = first
	}
	start = start.Truncate(time.Hour)
	if start.Before(a.obs[0].T) {
		start = start.Add(time.Hour)
	}
	var sum, count [2][24]float64
	var pooledSum, pooledCount [24]float64
	days := [2]map[string]bool{{}, {}}
	for h := start; !h.Add(time.Hour).After(a.now); h = h.Add(time.Hour) {
		drain := a.drainOver(h, h.Add(time.Hour))
		kind, hour := isWeekend(h), h.Hour()
		sum[kind][hour] += drain
		count[kind][hour]++
		pooledSum[hour] += drain
		pooledCount[hour]++
		days[kind][h.Format(time.DateOnly)] = true
	}
	var p usageProfile
	p.split = len(days[0]) >= minDaysPerKind && len(days[1]) >= minDaysPerKind
	for kind := range 2 {
		for hour := range 24 {
			s, c := pooledSum[hour], pooledCount[hour]
			if p.split {
				s, c = sum[kind][hour], count[kind][hour]
			}
			if c > 0 {
				p.rate[kind][hour] = s / c
			}
		}
	}
	return p
}

// learnedSegment is a stretch of the learned path with one burn rate.
type learnedSegment struct {
	start, stop time.Time
	from, rate  float64
}

// learnedPath plays the profile forward from now: hour by hour at the learned
// rate, stopping at 0 and refilling to 100 at each reset, like the
// current-burn projection.
func (a *accountModel) learnedPath(p usageProfile, end time.Time) []learnedSegment {
	var out []learnedSegment
	t, value, reset := a.now, a.r0, a.reset
	for t.Before(end) {
		stop := t.Truncate(time.Hour).Add(time.Hour)
		if !reset.IsZero() && reset.Before(stop) {
			stop = reset
		}
		if end.Before(stop) {
			stop = end
		}
		rate := p.at(t)
		out = append(out, learnedSegment{start: t, stop: stop, from: value, rate: rate})
		value = math.Max(0, value-rate*stop.Sub(t).Hours())
		if stop.Equal(reset) {
			value = 100
			reset = time.Time{}
			if a.period > 0 {
				reset = stop.Add(a.period)
			}
		}
		t = stop
	}
	return out
}

// learnedAt is the learned remaining at t and its drain there.
func learnedAt(path []learnedSegment, t time.Time) (float64, float64) {
	i := sort.Search(len(path), func(i int) bool { return path[i].stop.After(t) })
	if i == len(path) {
		i = len(path) - 1
	}
	s := path[i]
	value := math.Max(0, s.from-s.rate*t.Sub(s.start).Hours())
	if value == 0 {
		return 0, 0
	}
	return value, s.rate
}
