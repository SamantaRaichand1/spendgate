package server

import (
	"context"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/SamantaRaichand1/spendgate/internal/alerts"
	"github.com/SamantaRaichand1/spendgate/internal/store"
)

// forecastWindowDays is the trailing window for the recent-velocity
// projection. Seven days smooths weekday/weekend shape without
// hiding a genuine ramp for long.
const forecastWindowDays = 7

// Forecast projects a key's month-end spend from its settled ledger
// spend so far. Two velocities are reported because they answer
// different questions:
//
//   - Month-to-date velocity (spent / elapsed days this month) is
//     stable but slow to react: a key that ramped yesterday still
//     looks calm.
//   - Trailing-7-day velocity reacts to recent behaviour but is
//     noisier, and early in a month it mostly describes last month.
//
// ProjectedMonthEndMicroUSD uses the trailing velocity when the key
// has any spend in the trailing window (recent behaviour is what
// will actually recur), falling back to month-to-date otherwise;
// Basis says which. Everything is derived from settled spend only —
// in-flight reservations are not counted, so a forecast taken
// mid-burst understates by the holds then live.
type Forecast struct {
	// MonthSpentMicroUSD is settled spend since the 1st (UTC).
	MonthSpentMicroUSD int64 `json:"month_spent_micro_usd"`
	// MonthlyBudgetMicroUSD is the key's budget; 0 = unlimited.
	MonthlyBudgetMicroUSD int64 `json:"monthly_budget_micro_usd"`
	// DaysElapsed / DaysRemaining split the current UTC month at
	// the forecast instant (fractional; they sum to the month's
	// length in days).
	DaysElapsed   float64 `json:"days_elapsed"`
	DaysRemaining float64 `json:"days_remaining"`
	// DailyVelocityMicroUSD is the velocity behind the headline
	// projection; the two components are also reported separately.
	DailyVelocityMicroUSD         int64  `json:"daily_velocity_micro_usd"`
	MonthToDateVelocityMicroUSD   int64  `json:"month_to_date_velocity_micro_usd"`
	Trailing7DayVelocityMicroUSD  int64  `json:"trailing_7d_velocity_micro_usd"`
	Basis                         string `json:"basis"` // "trailing_7d" or "month_to_date"
	ProjectedMonthEndMicroUSD     int64  `json:"projected_month_end_micro_usd"`
	ProjectedMonthEndMonthToDate  int64  `json:"projected_month_end_month_to_date_micro_usd"`
	ProjectedMonthEndTrailing7Day int64  `json:"projected_month_end_trailing_7d_micro_usd"`
	// ProjectedPctOfBudget is the headline projection as a
	// percentage of the monthly budget; omitted when unlimited.
	ProjectedPctOfBudget *float64 `json:"projected_pct_of_budget,omitempty"`
	// WillExceedBudget is true when the headline projection passes
	// a finite monthly budget (already-exceeded counts).
	WillExceedBudget bool `json:"will_exceed_budget"`
	// BudgetExhaustionAt estimates when settled spend reaches the
	// monthly budget at the headline velocity. Nil when the budget
	// is unlimited, velocity is zero, exhaustion would fall after
	// month-end, or the budget is already exhausted (see
	// AlreadyExhausted).
	BudgetExhaustionAt *time.Time `json:"budget_exhaustion_at,omitempty"`
	AlreadyExhausted   bool       `json:"already_exhausted"`
	// Confidence is "low" with under a day of month elapsed,
	// "medium" under a week, else "high". Early-month projections
	// extrapolate a sliver of data over the whole month.
	Confidence string `json:"confidence"`
}

// computeForecast is the pure core: monthSpent is settled spend
// since monthStart(now), trailingSpent is settled spend in the
// trailing forecastWindowDays ending at now, keyCreatedAt bounds
// the trailing denominator for young keys.
func computeForecast(now time.Time, monthlyBudgetMicro, monthSpent, trailingSpent int64, keyCreatedAt time.Time) Forecast {
	now = now.UTC()
	start := monthStart(now)
	next := start.AddDate(0, 1, 0)
	elapsedDays := now.Sub(start).Hours() / 24
	remainingDays := next.Sub(now).Hours() / 24

	// Velocities divide by elapsed time, floored at one day so the
	// first hours of a month (or of a key's life) cannot turn a
	// single burst into an astronomical daily rate; Confidence
	// flags those early projections instead.
	mtdVelocity := float64(monthSpent) / math.Max(elapsedDays, 1)
	trailingDays := float64(forecastWindowDays)
	if age := now.Sub(keyCreatedAt).Hours() / 24; age < trailingDays {
		trailingDays = math.Max(age, 1)
	}
	trailingVelocity := float64(trailingSpent) / trailingDays

	basis := "month_to_date"
	velocity := mtdVelocity
	if trailingSpent > 0 {
		basis = "trailing_7d"
		velocity = trailingVelocity
	}
	project := func(v float64) int64 {
		return monthSpent + int64(math.Round(v*remainingDays))
	}
	projected := project(velocity)

	f := Forecast{
		MonthSpentMicroUSD:            monthSpent,
		MonthlyBudgetMicroUSD:         monthlyBudgetMicro,
		DaysElapsed:                   elapsedDays,
		DaysRemaining:                 remainingDays,
		DailyVelocityMicroUSD:         int64(math.Round(velocity)),
		MonthToDateVelocityMicroUSD:   int64(math.Round(mtdVelocity)),
		Trailing7DayVelocityMicroUSD:  int64(math.Round(trailingVelocity)),
		Basis:                         basis,
		ProjectedMonthEndMicroUSD:     projected,
		ProjectedMonthEndMonthToDate:  project(mtdVelocity),
		ProjectedMonthEndTrailing7Day: project(trailingVelocity),
		Confidence:                    "high",
	}
	switch {
	case elapsedDays < 1:
		f.Confidence = "low"
	case elapsedDays < 7:
		f.Confidence = "medium"
	}
	if monthlyBudgetMicro > 0 {
		pct := 100 * float64(projected) / float64(monthlyBudgetMicro)
		f.ProjectedPctOfBudget = &pct
		f.WillExceedBudget = projected > monthlyBudgetMicro
		f.AlreadyExhausted = monthSpent >= monthlyBudgetMicro
		if !f.AlreadyExhausted && velocity > 0 {
			daysToExhaust := float64(monthlyBudgetMicro-monthSpent) / velocity
			if daysToExhaust <= remainingDays {
				at := now.Add(time.Duration(daysToExhaust * float64(24*time.Hour)))
				f.BudgetExhaustionAt = &at
			}
		}
	}
	return f
}

// forecastFor loads the ledger sums a forecast needs for one key.
// monthSpent is passed in because keyViews already has it.
func (s *Server) forecastFor(ctx context.Context, key store.Key, monthSpent int64) (Forecast, error) {
	now := s.now()
	trailing, err := s.store.UsageForKey(ctx, key.ID,
		now.AddDate(0, 0, -forecastWindowDays))
	if err != nil {
		return Forecast{}, err
	}
	return computeForecast(now, key.MonthlyBudgetMicro, monthSpent,
		trailing.CostMicro, key.CreatedAt), nil
}

// checkForecastAlert enqueues one budget_forecast event when this
// request pushed the key's projected month-end spend across
// ForecastAlertPct percent of its monthly budget. The "before"
// projection is the same forecast recomputed at the same instant
// with this request's cost removed from both ledger sums (the cost
// was just recorded, so it sits in both the month and the trailing
// window), which makes the crossing exact under alertMu without
// storing alert state: restarts do not re-fire a projection already
// over the line, and steady spending over the line does not
// re-alert. A projection that later falls back under the line (time
// passing, velocity dropping) and re-crosses fires again — see
// alerts.ForecastCrossed. Caller holds alertMu.
func (s *Server) checkForecastAlert(ctx context.Context, key store.Key, costMicro int64) {
	// Effective threshold: the key's alert override wins over the
	// global FORECAST_ALERT_PCT, including 0 (disabled for this
	// key) or a value that enables the alert for this key alone.
	settings := s.alertSettingsFor(key)
	thresholdPct := settings.forecastAlertPct
	if thresholdPct <= 0 || key.MonthlyBudgetMicro <= 0 {
		return
	}
	now := s.now()
	month, err := s.store.UsageForKey(ctx, key.ID, monthStart(now))
	if err != nil {
		s.log.Error("forecast alert totals", "err", err, "key", key.Name)
		return
	}
	trailing, err := s.store.UsageForKey(ctx, key.ID,
		now.AddDate(0, 0, -forecastWindowDays))
	if err != nil {
		s.log.Error("forecast alert totals", "err", err, "key", key.Name)
		return
	}
	after := computeForecast(now, key.MonthlyBudgetMicro,
		month.CostMicro, trailing.CostMicro, key.CreatedAt)
	before := computeForecast(now, key.MonthlyBudgetMicro,
		month.CostMicro-costMicro, trailing.CostMicro-costMicro, key.CreatedAt)
	if !alerts.ForecastCrossed(key.MonthlyBudgetMicro, thresholdPct,
		before.ProjectedMonthEndMicroUSD, after.ProjectedMonthEndMicroUSD) {
		return
	}
	s.alerter.EnqueueTo(settings.webhookURL, alerts.Event{
		ID: store.NewID("evt_"), Type: "budget_forecast",
		KeyID: key.ID, KeyName: key.Name, Period: "monthly",
		ThresholdPct: thresholdPct, BudgetMicroUSD: key.MonthlyBudgetMicro,
		SpentMicroUSD: month.CostMicro, PeriodStart: monthStart(now), CreatedAt: now,
		ProjectedMonthEndMicroUSD: after.ProjectedMonthEndMicroUSD,
		DailyVelocityMicroUSD:     after.DailyVelocityMicroUSD,
		ForecastBasis:             after.Basis,
		Confidence:                after.Confidence,
		BudgetExhaustionAt:        after.BudgetExhaustionAt,
	})
}

// keyForecast serves GET /admin/keys/{id}/forecast.
func (s *Server) keyForecast(w http.ResponseWriter, r *http.Request) {
	key, err := s.store.GetKey(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		s.log.Error("forecast get key", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	month, err := s.store.UsageForKey(r.Context(), key.ID, monthStart(s.now()))
	if err != nil {
		s.log.Error("forecast month totals", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	f, err := s.forecastFor(r.Context(), key, month.CostMicro)
	if err != nil {
		s.log.Error("forecast trailing totals", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key_id": key.ID, "key_name": key.Name, "forecast": f,
	})
}
