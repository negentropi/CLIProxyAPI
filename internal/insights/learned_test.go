package insights

import (
	"math"
	"testing"
	"time"
)

// An account used only 14:00-15:00 each day, 10% per hour: at night its
// current burn is 0, so the burn projection stays flat, but the learned line
// drops 10% during tomorrow's 14:00 hour.
func TestForecastLearnedFollowsDailyHabit(t *testing.T) {
	now := time.Date(2026, 11, 11, 3, 0, 0, 0, time.UTC) // a Wednesday night
	reset := now.Add(5 * 24 * time.Hour)
	used := 0.0
	var observations []QuotaObservation
	for day := 4; day >= 1; day-- {
		start := time.Date(now.Year(), now.Month(), now.Day()-day, 14, 0, 0, 0, time.UTC)
		observations = append(observations, obs("a", start, used, reset))
		used += 10
		observations = append(observations, obs("a", start.Add(time.Hour), used, reset))
	}
	f := Forecast(ForecastInput{
		Now: now, From: now.Add(-24 * time.Hour), To: now.Add(48 * time.Hour), Burn: 3 * time.Hour,
		Horizon: 14 * 24 * time.Hour, Multiplier: 1,
		Accounts: []AccountSeries{{ID: "a", Weight: 2, Observations: observations}},
	})

	if f.LearnedDays != 3 { // whole days since the first reading, Nov 7 14:00
		t.Errorf("learned days = %d, want 3", f.LearnedDays)
	}
	at := func(points []PoolPoint, when time.Time) float64 {
		best := points[0]
		for _, p := range points {
			if absDuration(p.T.Sub(when)) < absDuration(best.T.Sub(when)) {
				best = p
			}
		}
		return best.Remaining
	}
	tomorrow := time.Date(2026, 11, 11, 14, 0, 0, 0, time.UTC)
	if v := at(f.Learned, now); !near(v, 120) {
		t.Errorf("learned at now = %v, want 120 (60%% left, weight 2)", v)
	}
	if v := at(f.Learned, tomorrow.Add(-time.Hour)); !near(v, 120) {
		t.Errorf("learned before 14:00 = %v, want idle at 120", v)
	}
	if v := at(f.Learned, tomorrow.Add(2*time.Hour)); v > 101 || v < 99 {
		t.Errorf("learned after 15:00 = %v, want about 100 (10%% burned, weight 2)", v)
	}
	if v := at(f.Projected, tomorrow.Add(2*time.Hour)); !near(v, 120) {
		t.Errorf("current-burn projection after 15:00 = %v, want flat 120", v)
	}
}

// Demand belongs to the operator, not to one account: when the busy account
// is used up, the learned line keeps draining the pool through the idle one,
// as the router would, instead of predicting that the idle one stays idle.
func TestForecastLearnedMovesDemandToAccountsWithQuota(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	reset := now.Add(10 * 24 * time.Hour)
	var busy []QuotaObservation
	for h := 0; h <= 96; h++ { // 1%/h for four days, ending used up
		busy = append(busy, obs("busy", now.Add(time.Duration(h-96)*time.Hour), math.Min(100, 4+float64(h)), reset))
	}
	idle := []QuotaObservation{obs("idle", now.Add(-96*time.Hour), 0, reset)}
	f := Forecast(ForecastInput{
		Now: now, From: now, To: now.Add(48 * time.Hour), Burn: 3 * time.Hour, Horizon: 14 * 24 * time.Hour, Multiplier: 1,
		Accounts: []AccountSeries{{ID: "busy", Observations: busy}, {ID: "idle", Observations: idle}},
	})
	last := f.Learned[len(f.Learned)-1]
	if !near(f.LearnedPerDay, 24) || last.Remaining > 100-48+1 || last.Remaining < 100-48-1 {
		t.Errorf("learned %v%%/day, pool after 48h = %v, want 24%%/day and about 52 (idle account serving the demand)", f.LearnedPerDay, last.Remaining)
	}
}

// Recent weeks count more than old ones, so a rising trend is followed.
func TestForecastLearnedFollowsRecentTrend(t *testing.T) {
	now := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	start := now.Add(-28 * 24 * time.Hour)
	reset := now.Add(30 * 24 * time.Hour)
	var observations []QuotaObservation
	used := 0.0
	for h := 0; h <= 28*24; h++ { // 0.05%/h for three weeks, then 0.25%/h
		observations = append(observations, obs("a", start.Add(time.Duration(h)*time.Hour), used, reset))
		if h < 21*24 {
			used += 0.05
		} else {
			used += 0.25
		}
	}
	f := Forecast(ForecastInput{
		Now: now, From: now, To: now.Add(24 * time.Hour), Burn: 3 * time.Hour, Horizon: 14 * 24 * time.Hour, Multiplier: 1,
		Accounts: []AccountSeries{{ID: "a", Observations: observations}},
	})
	flat := (21*0.05 + 7*0.25) / 28 * 24
	if f.LearnedPerDay <= flat*1.2 || f.LearnedRange[len(f.LearnedRange)-1].Low >= f.LearnedRange[len(f.LearnedRange)-1].High {
		t.Errorf("learned %.2f%%/day (flat month average %.2f) range %+v: want above the flat average and a real range", f.LearnedPerDay, flat, f.LearnedRange[len(f.LearnedRange)-1])
	}
}
