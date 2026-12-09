package insights

import (
	"math"
	"sort"
	"time"
)

// QuotaObservation is one persisted reading of one account's limit window.
// Readings are appended only when the used percent or the reset time changes.
type QuotaObservation struct {
	T             time.Time  `json:"t"`
	AuthID        string     `json:"authID"`
	Provider      string     `json:"provider"`
	Window        string     `json:"window"`
	WindowMinutes int        `json:"windowMinutes,omitempty"`
	UsedPercent   float64    `json:"usedPercent"`
	ResetsAt      *time.Time `json:"resetsAt,omitempty"`
}

// AccountSeries is one account's ascending observations of a single window kind.
// Weight is the account's plan size in base plans (a Claude Max 5x is 5 Pro
// plans), so the pool adds capacity, not account count. Zero means 1.
type AccountSeries struct {
	ID           string
	Weight       float64
	Observations []QuotaObservation
}

// ForecastInput selects what the pool forecast covers. From and To bound the
// sampled chart; Horizon bounds the stats (empty times, next reset).
type ForecastInput struct {
	Now        time.Time
	From, To   time.Time
	Burn       time.Duration
	Horizon    time.Duration
	Multiplier float64
	Accounts   []AccountSeries
}

// PoolPoint is the pool at one instant: remaining percent and drain in percent per hour.
type PoolPoint struct {
	T         time.Time `json:"t"`
	Remaining float64   `json:"remaining"`
	Drain     float64   `json:"drain"`
}

// LearnedRange is the learned projection's spread at one instant.
type LearnedRange struct {
	T    time.Time `json:"t"`
	Low  float64   `json:"low"`
	High float64   `json:"high"`
}

// ResetEvent is one or more accounts returning to 100% at the same moment.
type ResetEvent struct {
	T         time.Time `json:"t"`
	Delta     float64   `json:"delta"`
	Accounts  []string  `json:"accounts"`
	Projected bool      `json:"projected"`
}

// AccountForecast is one pool member's state at now.
type AccountForecast struct {
	ID          string     `json:"id"`
	Remaining   float64    `json:"remaining"`
	BurnPerHour float64    `json:"burnPerHour"`
	EmptyAt     *time.Time `json:"emptyAt,omitempty"`
	NextReset   *time.Time `json:"nextReset,omitempty"`
	ObservedAt  time.Time  `json:"observedAt"`
	// Measured is false when the readings cannot show the burn window yet:
	// history starts inside it and holds fewer than two readings there, so a
	// zero burn would only mean "not enough history", not "idle".
	Measured bool `json:"measured"`
}

// PoolForecast is the recorded and projected remaining capacity of a pool of
// accounts that share one window kind.
type PoolForecast struct {
	Capacity    float64     `json:"capacity"`
	Remaining   float64     `json:"remaining"`
	BurnPerHour float64     `json:"burnPerHour"`
	Recorded    []PoolPoint `json:"recorded"`
	Projected   []PoolPoint `json:"projected"`
	// Learned is a second projection driven by the pool's learned demand
	// (see learnPoolDemand) instead of the current burn, served the way the
	// router spreads requests. LearnedRange bounds it by the quietest and
	// busiest recent weeks. LearnedDays is how much history it learned from,
	// LearnedPerDay the pool percent a typical day uses.
	Learned        []PoolPoint       `json:"learned"`
	LearnedRange   []LearnedRange    `json:"learnedRange"`
	LearnedDays    int               `json:"learnedDays"`
	LearnedPerDay  float64           `json:"learnedPerDay"`
	Resets         []ResetEvent      `json:"resets"`
	PoolEmptyAt    *time.Time        `json:"poolEmptyAt,omitempty"`
	FirstEmptyAt   *time.Time        `json:"firstEmptyAt,omitempty"`
	FirstEmptyID   string            `json:"firstEmptyID,omitempty"`
	NextReset      *ResetEvent       `json:"nextReset,omitempty"`
	HistoryStart   *time.Time        `json:"historyStart,omitempty"`
	Observations   int               `json:"observations"`
	Accounts       []AccountForecast `json:"accounts"`
	Unknown        []string          `json:"unknown"`
	HorizonSeconds int64             `json:"horizonSeconds"`
	HorizonEnd     time.Time         `json:"horizonEnd"`
	// MeasuredAccounts counts pool accounts whose burn is measured; compare it
	// with len(Accounts) to tell a full, partial, or missing burn history.
	MeasuredAccounts int `json:"measuredAccounts"`
}

const (
	chartSamples = 240
	// Readings of the same reset taken a little apart (Codex derives some
	// resets from a relative "seconds left") are the same reset.
	resetTolerance = 2 * time.Minute
)

// accountModel answers "how much is left at t" for one account. Before now it
// step-holds the observations; from now on it drains at rate and refills to
// 100 at every reset.
type accountModel struct {
	id     string
	obs    []QuotaObservation
	period time.Duration
	now    time.Time
	rate   float64 // projected percent per hour, multiplier applied
	burn   float64 // measured percent per hour
	r0     float64
	reset  time.Time // first reset after now; zero when unknown
	weight float64   // pool percent per account percent
}

func newAccountModel(series AccountSeries, in ForecastInput) *accountModel {
	a := &accountModel{id: series.ID, obs: series.Observations, now: in.Now, weight: series.Weight}
	if a.weight <= 0 {
		a.weight = 1
	}
	last := a.obs[len(a.obs)-1]
	a.period = time.Duration(last.WindowMinutes) * time.Minute
	a.burn = a.drainOver(in.Now.Add(-in.Burn), in.Now) / in.Burn.Hours()
	a.rate = a.burn * in.Multiplier
	a.r0 = a.recordedAt(in.Now)
	if last.ResetsAt != nil {
		a.reset = *last.ResetsAt
		for !a.reset.After(in.Now) && a.period > 0 {
			a.reset = a.reset.Add(a.period)
		}
		if !a.reset.After(in.Now) {
			a.reset = time.Time{}
		}
	}
	return a
}

// measured reports whether the readings cover the burn window ending now:
// history starts at or before it, or at least two readings fall inside it.
func (a *accountModel) measured(burn time.Duration) bool {
	from := a.now.Add(-burn)
	if !a.obs[0].T.After(from) {
		return true
	}
	inside := 0
	for _, o := range a.obs {
		if !o.T.After(a.now) {
			inside++
		}
	}
	return inside >= 2
}

// accountRunway is when one window of an account first reaches 0% before the
// horizon, and whether its burn is measured. The pool forecast uses the same
// model, so a pool member's runway matches its EmptyAt.
func accountRunway(series AccountSeries, in ForecastInput) (*time.Time, bool) {
	if len(series.Observations) == 0 {
		return nil, false
	}
	if in.Burn <= 0 {
		in.Burn = 3 * time.Hour
	}
	m := newAccountModel(series, in)
	if empty := m.emptyIntervals(in.Now.Add(in.Horizon)); len(empty) > 0 {
		t := empty[0].from
		return &t, m.measured(in.Burn)
	}
	return nil, m.measured(in.Burn)
}

// heldAt returns the observation step-held at t and whether its reset has
// passed by t. Before the first observation the first reading is held
// backwards, since nothing better is known.
func (a *accountModel) heldAt(t time.Time) (QuotaObservation, bool) {
	i := sort.Search(len(a.obs), func(i int) bool { return a.obs[i].T.After(t) }) - 1
	if i < 0 {
		return a.obs[0], false
	}
	o := a.obs[i]
	return o, o.ResetsAt != nil && !t.Before(*o.ResetsAt)
}

// recordedAt is the remaining percent held at t. An observation whose reset
// has passed counts as a full window.
func (a *accountModel) recordedAt(t time.Time) float64 {
	o, passed := a.heldAt(t)
	if passed {
		return 100
	}
	return 100 - o.UsedPercent
}

// startsNewWindow reports whether going from prev to cur crossed a reset, so a
// rise in remaining is a real refill. A reading from an older window (a
// request that straddled the reset and finished late) is stale even though its
// reset has passed. Without reset times on both readings a rise is not trusted:
// an unseen refill then undercounts burn until usage passes the held low,
// which beats counting every out-of-order dip twice.
func startsNewWindow(prev QuotaObservation, prevPassed bool, cur QuotaObservation, curPassed bool) bool {
	if prev.ResetsAt == nil || cur.ResetsAt == nil {
		return false
	}
	if cur.ResetsAt.Before(prev.ResetsAt.Add(-resetTolerance)) {
		return false
	}
	return (curPassed && !prevPassed) || cur.ResetsAt.Sub(*prev.ResetsAt) > resetTolerance
}

// drainOver sums the drops in remaining between from and to. A rise inside
// the same window is a stale reading: overlapping requests can finish out of
// order, and the late one carries older, lower usage. It is skipped and the
// lowest remaining is held, so the next real drop is not counted twice. Only
// a rise across a reset moves the baseline up.
func (a *accountModel) drainOver(from, to time.Time) float64 {
	times := []time.Time{from}
	// Only the reading held at from and the ones after it can matter.
	first := max(0, sort.Search(len(a.obs), func(i int) bool { return a.obs[i].T.After(from) })-1)
	for _, o := range a.obs[first:] {
		if o.T.After(to) {
			break
		}
		if o.T.After(from) && !o.T.After(to) {
			times = append(times, o.T)
		}
		if o.ResetsAt != nil && o.ResetsAt.After(from) && !o.ResetsAt.After(to) {
			times = append(times, *o.ResetsAt)
		}
	}
	times = append(times, to)
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	drained := 0.0
	prev := a.recordedAt(from)
	prevObs, prevPassed := a.heldAt(from)
	for _, t := range times[1:] {
		cur := a.recordedAt(t)
		curObs, curPassed := a.heldAt(t)
		switch {
		case cur < prev:
			drained += prev - cur
		case cur > prev && !startsNewWindow(prevObs, prevPassed, curObs, curPassed):
			continue
		}
		prev, prevObs, prevPassed = cur, curObs, curPassed
	}
	return drained
}

// segments walks the projection from now: each segment starts full (or at r0
// for the first) and ends at the next reset or at end.
func (a *accountModel) segments(end time.Time, visit func(start, stop time.Time, startRemaining float64) bool) {
	start, remaining, reset := a.now, a.r0, a.reset
	for start.Before(end) {
		stop := end
		if !reset.IsZero() && reset.Before(end) {
			stop = reset
		}
		if !visit(start, stop, remaining) || stop.Equal(end) {
			return
		}
		start, remaining = reset, 100
		if a.period > 0 {
			reset = reset.Add(a.period)
		} else {
			reset = time.Time{}
		}
	}
}

func (a *accountModel) projectedAt(t time.Time) float64 {
	value := a.r0
	a.segments(t.Add(time.Nanosecond), func(start, _ time.Time, startRemaining float64) bool {
		if start.After(t) {
			return false
		}
		value = math.Max(0, startRemaining-a.rate*t.Sub(start).Hours())
		return true
	})
	return value
}

type interval struct{ from, to time.Time }

// emptyIntervals lists when the projection sits at 0 before end.
func (a *accountModel) emptyIntervals(end time.Time) []interval {
	var out []interval
	a.segments(end, func(start, stop time.Time, startRemaining float64) bool {
		switch {
		case startRemaining <= 0:
			out = append(out, interval{start, stop})
		case a.rate > 0:
			zero := start.Add(time.Duration(startRemaining / a.rate * float64(time.Hour)))
			if zero.Before(stop) {
				out = append(out, interval{zero, stop})
			}
		}
		return true
	})
	return out
}

type accountReset struct {
	t     time.Time
	delta float64
	id    string
	proj  bool
}

func (a *accountModel) resets(from, to time.Time) []accountReset {
	var out []accountReset
	var last time.Time
	for _, o := range a.obs {
		if o.ResetsAt == nil {
			continue
		}
		r := *o.ResetsAt
		if r.Before(from) || r.After(to) || r.After(a.now) || !r.After(o.T) || absDuration(r.Sub(last)) < resetTolerance {
			continue
		}
		// A later reading can replace the window before it resets (a plan
		// change moves the reset); then this reset never happened.
		if held, _ := a.heldAt(r.Add(-time.Nanosecond)); held.ResetsAt == nil || absDuration(held.ResetsAt.Sub(r)) >= resetTolerance {
			continue
		}
		last = r
		out = append(out, accountReset{t: r, delta: (100 - a.recordedAt(r.Add(-time.Nanosecond))) * a.weight, id: a.id})
	}
	a.segments(to, func(start, stop time.Time, _ float64) bool {
		if stop.Equal(to) || stop.Before(from) {
			return true
		}
		before := a.projectedAt(stop.Add(-time.Nanosecond))
		out = append(out, accountReset{t: stop, delta: (100 - before) * a.weight, id: a.id, proj: true})
		return true
	})
	return out
}

// Forecast models the pool of accounts that share one window kind. Accounts
// without observations are listed as unknown and left out of the pool. Pool
// figures are weighted by plan size; per-account figures stay in the account's
// own percent.
func Forecast(in ForecastInput) PoolForecast {
	out := PoolForecast{
		Recorded: []PoolPoint{}, Projected: []PoolPoint{}, Learned: []PoolPoint{}, LearnedRange: []LearnedRange{}, Resets: []ResetEvent{},
		Accounts: []AccountForecast{}, Unknown: []string{},
		HorizonSeconds: int64(in.Horizon.Seconds()), HorizonEnd: in.Now.Add(in.Horizon).UTC(),
	}
	if in.Burn <= 0 {
		in.Burn = 3 * time.Hour
	}
	var models []*accountModel
	for _, series := range in.Accounts {
		if len(series.Observations) == 0 {
			out.Unknown = append(out.Unknown, series.ID)
			continue
		}
		m := newAccountModel(series, in)
		models = append(models, m)
		first := series.Observations[0].T
		if out.HistoryStart == nil || first.Before(*out.HistoryStart) {
			out.HistoryStart = &first
		}
		out.Observations += len(series.Observations)
	}
	if len(models) == 0 {
		return out
	}

	horizonEnd := in.Now.Add(in.Horizon)
	for _, m := range models {
		out.Capacity += 100 * m.weight
		out.Remaining += m.r0 * m.weight
		out.BurnPerHour += m.burn * m.weight
		af := AccountForecast{ID: m.id, Remaining: m.r0, BurnPerHour: m.burn, ObservedAt: m.obs[len(m.obs)-1].T, Measured: m.measured(in.Burn)}
		if af.Measured {
			out.MeasuredAccounts++
		}
		if !m.reset.IsZero() {
			r := m.reset
			af.NextReset = &r
		}
		if empty := m.emptyIntervals(horizonEnd); len(empty) > 0 {
			t := empty[0].from
			af.EmptyAt = &t
			if out.FirstEmptyAt == nil || t.Before(*out.FirstEmptyAt) {
				out.FirstEmptyAt, out.FirstEmptyID = &t, m.id
			}
		}
		out.Accounts = append(out.Accounts, af)
	}
	out.PoolEmptyAt = poolEmptyAt(models, horizonEnd)

	for _, e := range mergeResets(models, in.Now, horizonEnd) {
		if e.Projected && out.NextReset == nil {
			next := e
			out.NextReset = &next
		}
	}
	if resets := mergeResets(models, in.From, in.To); resets != nil {
		out.Resets = resets
	}

	demand, days := learnPoolDemand(models, in.Now)
	out.LearnedDays = days
	for hr := range 24 {
		out.LearnedPerDay += (5*demand.rate[0][hr] + 2*demand.rate[1][hr]) / 7
	}
	var learned, learnedLow, learnedHigh []learnedPoint
	if in.To.After(in.Now) {
		learned = simulateDemand(models, demand, 1, in.Now, in.To)
		learnedLow = simulateDemand(models, demand, demand.low, in.Now, in.To)
		learnedHigh = simulateDemand(models, demand, demand.high, in.Now, in.To)
	}

	for _, t := range sampleTimes(in, out.Resets, out.HistoryStart) {
		p := PoolPoint{T: t}
		if !t.Before(in.Now) && learned != nil {
			l := learnedAt(learned, t)
			out.Learned = append(out.Learned, PoolPoint{T: t, Remaining: l.remaining, Drain: l.drain})
			// Busier use leaves less: the high-demand run is the range's low end.
			out.LearnedRange = append(out.LearnedRange, LearnedRange{T: t, Low: learnedAt(learnedHigh, t).remaining, High: learnedAt(learnedLow, t).remaining})
		}
		if t.After(in.Now) {
			for _, m := range models {
				v := m.projectedAt(t)
				p.Remaining += v * m.weight
				if v > 0 {
					p.Drain += m.rate * m.weight
				}
			}
			out.Projected = append(out.Projected, p)
			continue
		}
		for _, m := range models {
			p.Remaining += m.recordedAt(t) * m.weight
			p.Drain += m.drainOver(t.Add(-in.Burn), t) / in.Burn.Hours() * m.weight
		}
		out.Recorded = append(out.Recorded, p)
		if t.Equal(in.Now) {
			proj := p
			proj.Drain = 0
			for _, m := range models {
				if m.r0 > 0 {
					proj.Drain += m.rate * m.weight
				}
			}
			out.Projected = append(out.Projected, proj)
		}
	}
	return out
}

// poolEmptyAt is the first moment every account sits at 0 at once.
func poolEmptyAt(models []*accountModel, end time.Time) *time.Time {
	all := make([][]interval, len(models))
	var candidates []time.Time
	for i, m := range models {
		all[i] = m.emptyIntervals(end)
		if len(all[i]) == 0 {
			return nil
		}
		for _, iv := range all[i] {
			candidates = append(candidates, iv.from)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Before(candidates[j]) })
	for _, t := range candidates {
		inAll := true
		for _, ivs := range all {
			if !containsTime(ivs, t) {
				inAll = false
				break
			}
		}
		if inAll {
			return &t
		}
	}
	return nil
}

func containsTime(ivs []interval, t time.Time) bool {
	for _, iv := range ivs {
		if !t.Before(iv.from) && t.Before(iv.to) {
			return true
		}
	}
	return false
}

// mergeResets groups per-account resets that land together, so aligned
// weekly resets read as one "+N%" jump on the pool.
func mergeResets(models []*accountModel, from, to time.Time) []ResetEvent {
	var all []accountReset
	for _, m := range models {
		all = append(all, m.resets(from, to)...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
	var out []ResetEvent
	for _, r := range all {
		if r.delta < 0.5 {
			continue
		}
		if n := len(out); n > 0 && r.t.Sub(out[n-1].T) < resetTolerance && out[n-1].Projected == r.proj {
			out[n-1].Delta += r.delta
			out[n-1].Accounts = append(out[n-1].Accounts, r.id)
			continue
		}
		out = append(out, ResetEvent{T: r.t, Delta: r.delta, Accounts: []string{r.id}, Projected: r.proj})
	}
	return out
}

// sampleTimes is an even grid over the view plus now and both sides of every
// reset, so jumps draw as vertical steps instead of ramps.
func sampleTimes(in ForecastInput, resets []ResetEvent, historyStart *time.Time) []time.Time {
	from := in.From
	if historyStart != nil && historyStart.After(from) {
		from = *historyStart
	}
	if !in.To.After(from) {
		return nil
	}
	step := in.To.Sub(from) / chartSamples
	if step < time.Minute {
		step = time.Minute
	}
	var times []time.Time
	for t := from; !t.After(in.To); t = t.Add(step) {
		times = append(times, t)
	}
	times = append(times, in.To)
	if !in.Now.Before(from) && !in.Now.After(in.To) {
		times = append(times, in.Now)
	}
	for _, r := range resets {
		if r.T.After(from) {
			times = append(times, r.T.Add(-time.Second), r.T)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	out := times[:0]
	for i, t := range times {
		if i == 0 || !t.Equal(times[i-1]) {
			out = append(out, t)
		}
	}
	return out
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
