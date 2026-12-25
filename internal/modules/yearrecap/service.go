// Package yearrecap is Maskani's Year in Review: the estate's year in the shared httpware/recap
// shape.
//
// Every figure comes from the staff dashboard's Insights (reports.Service.Insights), run over the
// recap's twelve months, so the recap and the dashboard can never disagree and no query is
// written twice. Insights is grouped SQL on the read replica with its own short cache, so the
// recap needs no snapshot table, job or cache of its own; a refresh drops that cache.
package yearrecap

import (
	"context"
	"errors"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.uber.org/zap"

	"github.com/bengobox/maskani-api/internal/modules/reports"
)

// Source names Maskani's cards in a combined recap.
const Source = "maskani"

// Insights is the dashboard's business view over a month range (reports.Service.Insights).
type Insights interface {
	Insights(ctx context.Context, sc reports.Scope, f reports.DashboardFilter) (*reports.Insights, error)
	Invalidate(tenantID uuid.UUID)
}

// TenantSettings gives the tenant's timezone, currency and recap override
// (settings.Service.RecapSettings).
type TenantSettings func(ctx context.Context, tenantID uuid.UUID) (timezone, currency string, override map[string]any, err error)

// Service computes the recaps.
type Service struct {
	insights Insights
	tenant   TenantSettings
	log      *zap.Logger
	now      func() time.Time
}

// NewService builds the service. A nil tenant settings reader keeps the platform defaults.
func NewService(insights Insights, tenant TenantSettings, log *zap.Logger) *Service {
	if log == nil {
		log = zap.NewNop()
	}
	return &Service{insights: insights, tenant: tenant, log: log.Named("yearrecap"), now: time.Now}
}

// Settings are the built-in defaults with RECAP_DEFAULTS laid over, then the tenant's timezone,
// then the tenant's own override (settings metadata "year_recap", which may set its own timezone).
// It also returns the tenant's currency. A bad layer is logged and skipped, never fatal.
func (s *Service) Settings(ctx context.Context, tenantID uuid.UUID) (recap.Settings, string) {
	st, err := recap.PlatformDefaults()
	if err != nil {
		s.log.Warn("RECAP_DEFAULTS ignored", zap.Error(err))
	}
	currency := "KES"
	if s.tenant == nil {
		return st, currency
	}
	tz, cur, override, err := s.tenant(ctx, tenantID)
	if err != nil {
		s.log.Warn("tenant settings not read, using the defaults", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return st, currency
	}
	if cur != "" {
		currency = cur
	}
	layers := []struct {
		name string
		m    map[string]any
	}{{"timezone", nil}, {"tenant", override}}
	if tz != "" {
		layers[0].m = map[string]any{"timezone": tz}
	}
	for _, l := range layers {
		if len(l.m) == 0 {
			continue
		}
		next, err := st.ApplyMap(l.m)
		if err != nil {
			s.log.Warn("recap override ignored", zap.String("layer", l.name), zap.String("tenant_id", tenantID.String()), zap.Error(err))
			continue
		}
		st = next
	}
	return st, currency
}

// Business returns the estate's year for the caller's properties, or nil when that year is not
// open.
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, sc reports.Scope, year int) (*recap.Recap, error) {
	st, currency := s.Settings(ctx, tenantID)
	now := s.now()
	if !st.Open(year, now) {
		return nil, nil
	}
	w := st.Window(year, now)
	loc, err := time.LoadLocation(st.Timezone)
	if err != nil {
		loc = time.UTC
	}
	f := reports.DashboardFilter{
		From: w.From.In(loc).Format("2006-01"),
		To:   w.CoveredTo.Add(-time.Microsecond).In(loc).Format("2006-01"),
	}
	ins, err := s.insights.Insights(ctx, sc, f)
	if err != nil {
		return nil, err
	}
	r, err := cards(ins, f, w, st, currency, now)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Launcher returns the recap the dashboard banner promotes now, or nil outside the season.
func (s *Service) Launcher(ctx context.Context, tenantID uuid.UUID, sc reports.Scope) (*recap.Recap, error) {
	st, _ := s.Settings(ctx, tenantID)
	year, ok := st.LauncherYear(s.now())
	if !ok {
		return nil, nil
	}
	return s.Business(ctx, tenantID, sc, year)
}

// Refresh drops the dashboard's cached figures for the tenant so the next read is fresh.
func (s *Service) Refresh(tenantID uuid.UUID) { s.insights.Invalidate(tenantID) }

func cards(ins *reports.Insights, f reports.DashboardFilter, w recap.Window, st recap.Settings, currency string, now time.Time) (recap.Recap, error) {
	var (
		bestPeriod     string
		best           decimal.Decimal
		closed, signed int
		sales          decimal.Decimal
		inRange        = func(p string) bool { return p >= f.From && p <= f.To }
	)
	for _, m := range ins.Months {
		if !inRange(m.Period) {
			continue
		}
		if m.Collected.GreaterThan(best) {
			best, bestPeriod = m.Collected, m.Period
		}
		closed += m.WorkClosed
		signed += m.ContractsSigned
		sales = sales.Add(m.SalesValue)
	}
	month := time.Month(0)
	if t, err := time.Parse("2006-01", bestPeriod); err == nil {
		month = t.Month()
	}
	k := ins.KPIs
	collected := k.Collected.Value.InexactFloat64()

	b := recap.NewBuilder(recap.ScopeBusiness, "", Source, w, st).
		Stat("maskani_collected", round2(collected), currency).
		Stat("maskani_collection_rate", round1(k.CollectionRate.Value), "%").
		Peak("best_month", recap.MonthLabel(month, st.Locale), round2(best.InexactFloat64()), currency).
		Stat("maskani_requests_closed", float64(closed), "requests").
		Stat("maskani_contracts", float64(signed), "contracts").
		Stat("maskani_sales_value", round2(sales.InexactFloat64()), currency)
	if k.OccupancyPct != nil && collected > 0 {
		// Occupancy is today's, so it only joins a year that had activity.
		b.Stat("maskani_occupancy", round1(*k.OccupancyPct), "%")
	}
	if k.Collected.LastYear != nil {
		b.Growth("maskani_growth", round2(collected), round2(k.Collected.LastYear.InexactFloat64()), currency)
	}
	r, err := b.Build(now)
	if errors.Is(err, recap.ErrNoActivity) {
		return empty(w, st, now), nil
	}
	return r, err
}

func round1(d decimal.Decimal) float64 { return d.Round(1).InexactFloat64() }

func round2(v float64) float64 { return decimal.NewFromFloat(v).Round(2).InexactFloat64() }

// empty is a year with nothing to show, so the viewer can say so.
func empty(w recap.Window, st recap.Settings, now time.Time) recap.Recap {
	return recap.Recap{
		Contract: recap.ContractVersion, Scope: recap.ScopeBusiness, Year: w.Year, Label: st.Label,
		Locale: st.Locale, Timezone: st.Timezone, PeriodFrom: w.From, PeriodTo: w.To, CoveredTo: w.CoveredTo,
		Final: w.Final, ComputedAt: now.UTC(), Version: 1, Sources: []string{Source},
		Missing: []recap.MissingSource{{Source: Source, Reason: "no_activity"}}, Cards: []recap.Card{},
	}
}
