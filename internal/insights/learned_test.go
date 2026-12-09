package insights

import (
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
