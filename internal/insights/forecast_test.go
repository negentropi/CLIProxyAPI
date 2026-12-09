package insights

import (
	"math"
	"testing"
	"time"
)

const week = 7 * 24 * 60

func obs(id string, at time.Time, used float64, resetsAt time.Time) QuotaObservation {
	return QuotaObservation{T: at, AuthID: id, Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: used, ResetsAt: &resetsAt}
}

func hours(n float64) time.Duration { return time.Duration(n * float64(time.Hour)) }

func forecastAt(accounts []AccountSeries, burn time.Duration, multiplier float64) PoolForecast {
	return Forecast(ForecastInput{
		Now: testNow, From: testNow.Add(-24 * time.Hour), To: testNow.Add(24 * time.Hour),
		Burn: burn, Horizon: 14 * 24 * time.Hour, Multiplier: multiplier, Accounts: accounts,
	})
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func sameTime(t *time.Time, want time.Time) bool {
	return t != nil && absDuration(t.Sub(want)) < time.Second
}

func valueAt(points []PoolPoint, at time.Time) (float64, bool) {
	for _, p := range points {
		if p.T.Equal(at) {
			return p.Remaining, true
		}
	}
	return 0, false
}

func TestForecastDrainsAndRefillsAtReset(t *testing.T) {
	reset := testNow.Add(2 * time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-3*time.Hour), 40, reset),
		obs("a", testNow, 46, reset),
	}}
	f := forecastAt([]AccountSeries{a}, 3*time.Hour, 1)

	if f.Capacity != 100 || !near(f.Remaining, 54) || !near(f.BurnPerHour, 2) {
		t.Fatalf("capacity %v remaining %v burn %v, want 100, 54, 2%%/h", f.Capacity, f.Remaining, f.BurnPerHour)
	}
	if v, ok := valueAt(f.Projected, reset); !ok || !near(v, 100) {
		t.Errorf("projected at reset = %v (%v), want refilled to 100", v, ok)
	}
	if v, ok := valueAt(f.Projected, reset.Add(-time.Second)); !ok || !near(v, 50) {
		t.Errorf("projected just before reset = %v, want 54 - 2*2h = 50", v)
	}
	if f.NextReset == nil || !f.NextReset.T.Equal(reset) || !near(f.NextReset.Delta, 50) {
		t.Errorf("next reset = %+v, want +50%% at %v", f.NextReset, reset)
	}
	// After the reset it drains 100% at 2%/h: empty 50h later, well before the next weekly reset.
	if !sameTime(f.PoolEmptyAt, reset.Add(50*time.Hour)) || f.FirstEmptyID != "a" {
		t.Errorf("pool empty at %v first %q, want %v", f.PoolEmptyAt, f.FirstEmptyID, reset.Add(50*time.Hour))
	}
	if last := f.Recorded[len(f.Recorded)-1]; !last.T.Equal(testNow) || !near(last.Remaining, 54) {
		t.Errorf("recorded ends at %+v, want now at 54", last)
	}
	if first := f.Projected[0]; !first.T.Equal(testNow) || !near(first.Drain, 2) {
		t.Errorf("projection starts at %+v, want now draining 2%%/h", first)
	}
}

func TestForecastMultiplierScalesProjectionOnly(t *testing.T) {
	reset := testNow.Add(100 * time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-3*time.Hour), 40, reset),
		obs("a", testNow, 46, reset),
	}}
	for _, tc := range []struct {
		multiplier float64
		emptyIn    time.Duration
	}{{1, 27 * time.Hour}, {2, hours(13.5)}, {0.5, 54 * time.Hour}} {
		f := forecastAt([]AccountSeries{a}, 3*time.Hour, tc.multiplier)
		if !near(f.BurnPerHour, 2) {
			t.Errorf("x%v: measured burn = %v, want 2 regardless of multiplier", tc.multiplier, f.BurnPerHour)
		}
		if !sameTime(f.Accounts[0].EmptyAt, testNow.Add(tc.emptyIn)) {
			t.Errorf("x%v: empty at %v, want now+%v", tc.multiplier, f.Accounts[0].EmptyAt, tc.emptyIn)
		}
	}
}

func TestForecastPoolEmptyNeedsEveryAccountEmptyAtOnce(t *testing.T) {
	aReset := testNow.Add(12 * time.Hour)
	bReset := testNow.Add(6 * 24 * time.Hour)
	accounts := []AccountSeries{
		{ID: "a", Observations: []QuotaObservation{obs("a", testNow.Add(-3*time.Hour), 74, aReset), obs("a", testNow, 80, aReset)}},
		{ID: "b", Observations: []QuotaObservation{obs("b", testNow.Add(-3*time.Hour), 54, bReset), obs("b", testNow, 60, bReset)}},
	}
	f := forecastAt(accounts, 3*time.Hour, 1)

	// a: 20% at 2%/h empties at +10h, refills at +12h, empties again at +62h.
	// b: 40% at 2%/h empties at +20h and stays empty until +6d.
	if !sameTime(f.FirstEmptyAt, testNow.Add(10*time.Hour)) || f.FirstEmptyID != "a" {
		t.Errorf("first empty = %v %q, want a at +10h", f.FirstEmptyAt, f.FirstEmptyID)
	}
	if !sameTime(f.PoolEmptyAt, testNow.Add(62*time.Hour)) {
		t.Errorf("pool empty = %v, want +62h when a's second drain meets b", f.PoolEmptyAt)
	}
}

func TestForecastIdleAndUnknownAccounts(t *testing.T) {
	reset := testNow.Add(48 * time.Hour)
	accounts := []AccountSeries{
		{ID: "busy", Observations: []QuotaObservation{obs("busy", testNow.Add(-time.Hour), 10, reset), obs("busy", testNow.Add(-10*time.Minute), 13, reset)}},
		{ID: "idle", Observations: []QuotaObservation{obs("idle", testNow.Add(-20*time.Hour), 30, reset)}},
		{ID: "never-seen"},
	}
	f := forecastAt(accounts, time.Hour, 1)

	if f.Capacity != 200 || !near(f.Remaining, 87+70) {
		t.Errorf("capacity %v remaining %v, want the two observed accounts only (200, 157)", f.Capacity, f.Remaining)
	}
	if len(f.Unknown) != 1 || f.Unknown[0] != "never-seen" {
		t.Errorf("unknown = %v", f.Unknown)
	}
	for _, a := range f.Accounts {
		if a.ID == "idle" && (a.BurnPerHour != 0 || a.EmptyAt != nil) {
			t.Errorf("idle account = %+v, want no burn and no empty time", a)
		}
	}
	if f.PoolEmptyAt != nil {
		t.Errorf("pool empty = %v, want none while the idle account holds 70%%", f.PoolEmptyAt)
	}
}

func TestForecastRecordedResetIsNotBurn(t *testing.T) {
	oldReset := testNow.Add(-5 * time.Hour)
	newReset := testNow.Add(5 * 24 * time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-10*time.Hour), 90, oldReset),
		obs("a", testNow.Add(-time.Hour), 3, newReset),
	}}
	f := forecastAt([]AccountSeries{a}, 6*time.Hour, 1)

	// 10% left, refilled to 100 at -5h (not burn), then 3% used: 3% over 6h.
	if !near(f.BurnPerHour, 0.5) || !near(f.Remaining, 97) {
		t.Errorf("burn %v remaining %v, want 0.5%%/h and 97", f.BurnPerHour, f.Remaining)
	}
	if len(f.Resets) != 1 || f.Resets[0].Projected || !f.Resets[0].T.Equal(oldReset) || !near(f.Resets[0].Delta, 90) {
		t.Fatalf("resets = %+v, want one recorded +90%% at -5h", f.Resets)
	}
	if v, ok := valueAt(f.Recorded, oldReset); !ok || !near(v, 100) {
		t.Errorf("recorded at reset = %v, want 100 before the next reading arrives", v)
	}
}

func TestForecastRollsStaleResetForward(t *testing.T) {
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-8*24*time.Hour), 50, testNow.Add(-24*time.Hour)),
	}}
	f := forecastAt([]AccountSeries{a}, 3*time.Hour, 1)

	if !near(f.Remaining, 100) {
		t.Errorf("remaining = %v, want 100 after an unobserved reset", f.Remaining)
	}
	if want := testNow.Add(6 * 24 * time.Hour); !sameTime(f.Accounts[0].NextReset, want) {
		t.Errorf("next reset = %v, want one period after the stale one (%v)", f.Accounts[0].NextReset, want)
	}
}

func TestForecastMergesAlignedResets(t *testing.T) {
	reset := testNow.Add(3 * time.Hour)
	accounts := []AccountSeries{
		{ID: "a", Observations: []QuotaObservation{obs("a", testNow, 30, reset)}},
		{ID: "b", Observations: []QuotaObservation{obs("b", testNow, 47, reset.Add(30*time.Second))}},
	}
	f := forecastAt(accounts, 3*time.Hour, 1)

	if f.NextReset == nil || !near(f.NextReset.Delta, 77) || len(f.NextReset.Accounts) != 2 {
		t.Fatalf("next reset = %+v, want one +77%% jump for both accounts", f.NextReset)
	}
}

func TestForecastWithoutObservations(t *testing.T) {
	f := forecastAt([]AccountSeries{{ID: "a"}}, 3*time.Hour, 1)
	if f.Capacity != 0 || len(f.Recorded) != 0 || len(f.Projected) != 0 || len(f.Unknown) != 1 {
		t.Errorf("empty forecast = %+v", f)
	}
}

// Overlapping requests can finish out of order: the late one carries older,
// lower usage. Used goes 50 -> 52 -> 51 (stale) -> 52, so 2% was drained, not 3%.
func TestForecastStaleReadingIsNotCountedTwice(t *testing.T) {
	reset := testNow.Add(3 * 24 * time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-5*time.Hour), 50, reset),
		obs("a", testNow.Add(-4*time.Hour), 52, reset),
		obs("a", testNow.Add(-3*time.Hour), 51, reset.Add(time.Second)),
		obs("a", testNow.Add(-2*time.Hour), 52, reset),
	}}
	f := forecastAt([]AccountSeries{a}, 6*time.Hour, 1)
	if want := 2.0 / 6; !near(f.BurnPerHour, want) {
		t.Errorf("burn %v, want %v (2%% over 6h)", f.BurnPerHour, want)
	}
}

// A request that straddles a reset can be recorded after the first new-window
// reading while still carrying the old window. Its passed reset must not lift
// the baseline back to 100: used 5 -> (stale old window) -> 6 drained 1%, not 6%.
func TestForecastStaleOldWindowAfterResetIsNotARefill(t *testing.T) {
	oldReset := testNow.Add(-3 * time.Hour)
	newReset := oldReset.Add(7 * 24 * time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-2*time.Hour), 5, newReset),
		obs("a", testNow.Add(-90*time.Minute), 85, oldReset),
		obs("a", testNow.Add(-time.Hour), 6, newReset),
	}}
	f := forecastAt([]AccountSeries{a}, 2*time.Hour, 1)
	if want := 1.0 / 2; !near(f.BurnPerHour, want) {
		t.Errorf("burn %v, want %v (1%% over 2h)", f.BurnPerHour, want)
	}
}

// Readings without a reset time give no evidence of a refill, so an
// out-of-order dip is still held: 50 -> 52 -> 51 -> 52 is 2%, not 3%.
func TestForecastStaleReadingWithoutResetTime(t *testing.T) {
	series := []QuotaObservation{}
	for i, used := range []float64{50, 52, 51, 52} {
		o := obs("a", testNow.Add(time.Duration(i-5)*time.Hour), used, testNow)
		o.ResetsAt = nil
		series = append(series, o)
	}
	f := forecastAt([]AccountSeries{{ID: "a", Observations: series}}, 6*time.Hour, 1)
	if want := 2.0 / 6; !near(f.BurnPerHour, want) {
		t.Errorf("burn %v, want %v (2%% over 6h)", f.BurnPerHour, want)
	}
}

// Burn is measured only once readings cover the burn window; one fresh reading
// says nothing about burn, while old history with no change means idle.
func TestForecastMeasuredBurn(t *testing.T) {
	reset := testNow.Add(48 * time.Hour)
	f := forecastAt([]AccountSeries{
		{ID: "fresh", Observations: []QuotaObservation{obs("fresh", testNow.Add(-30*time.Minute), 10, reset)}},
		{ID: "two", Observations: []QuotaObservation{obs("two", testNow.Add(-30*time.Minute), 10, reset), obs("two", testNow.Add(-5*time.Minute), 12, reset)}},
		{ID: "old", Observations: []QuotaObservation{obs("old", testNow.Add(-5*time.Hour), 10, reset)}},
	}, 3*time.Hour, 1)
	want := map[string]bool{"fresh": false, "two": true, "old": true}
	for _, a := range f.Accounts {
		if a.Measured != want[a.ID] {
			t.Errorf("%s measured = %v, want %v", a.ID, a.Measured, want[a.ID])
		}
	}
	if f.MeasuredAccounts != 2 || len(f.Accounts) != 3 || !f.HorizonEnd.Equal(testNow.Add(14*24*time.Hour)) {
		t.Errorf("pool measured %d of %d, horizon end %v; want 2 of 3 (partial)", f.MeasuredAccounts, len(f.Accounts), f.HorizonEnd)
	}
	if only := forecastAt([]AccountSeries{{ID: "fresh", Observations: []QuotaObservation{obs("fresh", testNow.Add(-30*time.Minute), 10, reset)}}}, 3*time.Hour, 1); only.MeasuredAccounts != 0 {
		t.Errorf("pool with one fresh reading has %d measured accounts", only.MeasuredAccounts)
	}
}

// A Max 5x account holds five Pro plans of quota, so the pool counts it as 500%:
// a Pro at 50% left plus a Max 5x at 80% left is 450% of 600%, not 130% of 200%.
func TestForecastWeightsAccountsByPlan(t *testing.T) {
	reset := testNow.Add(3 * time.Hour)
	accounts := []AccountSeries{
		{ID: "pro", Weight: 1, Observations: []QuotaObservation{
			obs("pro", testNow.Add(-3*time.Hour), 44, reset), obs("pro", testNow, 50, reset),
		}},
		{ID: "max", Weight: 5, Observations: []QuotaObservation{
			obs("max", testNow.Add(-3*time.Hour), 17, reset), obs("max", testNow, 20, reset),
		}},
	}
	f := forecastAt(accounts, 3*time.Hour, 1)

	if f.Capacity != 600 || !near(f.Remaining, 450) || !near(f.BurnPerHour, 2+5) {
		t.Fatalf("capacity %v remaining %v burn %v, want 600, 450, 7%%/h", f.Capacity, f.Remaining, f.BurnPerHour)
	}
	if v, ok := valueAt(f.Recorded, testNow); !ok || !near(v, 450) {
		t.Errorf("recorded at now = %v, want 450", v)
	}
	// Just before the reset: pro 50-3*2=44, max (80-3*1)*5=385.
	if v, ok := valueAt(f.Projected, reset.Add(-time.Second)); !ok || !near(v, 429) {
		t.Errorf("projected before reset = %v, want 429", v)
	}
	if f.NextReset == nil || !near(f.NextReset.Delta, 56+115) {
		t.Errorf("next reset = %+v, want +171%%", f.NextReset)
	}
	// Account rows stay in the account's own percent.
	for _, a := range f.Accounts {
		if a.ID == "max" && (!near(a.Remaining, 80) || !near(a.BurnPerHour, 1)) {
			t.Errorf("max account = %+v, want its own 80%% left and 1%%/h", a)
		}
	}
}

// A window can be replaced before it resets (a plan change moves the reset).
// The old reset never happens, so it must not show as a recorded "+N%" jump.
func TestForecastSupersededResetIsNotRecorded(t *testing.T) {
	oldReset, newReset := testNow.Add(-2*time.Hour), testNow.Add(20*time.Hour)
	a := AccountSeries{ID: "a", Observations: []QuotaObservation{
		obs("a", testNow.Add(-20*time.Hour), 20, oldReset),
		obs("a", testNow.Add(-10*time.Hour), 8, newReset),
		obs("a", testNow.Add(-time.Hour), 100, newReset),
	}}
	f := forecastAt([]AccountSeries{a}, 3*time.Hour, 1)
	for _, r := range f.Resets {
		if !r.Projected && absDuration(r.T.Sub(oldReset)) < time.Minute {
			t.Errorf("recorded reset at the superseded %v: %+v", oldReset, r)
		}
	}
}
