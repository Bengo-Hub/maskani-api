package yearrecap

import (
	"context"
	"testing"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"github.com/bengobox/maskani-api/internal/modules/reports"
)

type fakeInsights struct {
	got         reports.DashboardFilter
	out         *reports.Insights
	invalidated uuid.UUID
}

func (f *fakeInsights) Insights(_ context.Context, _ reports.Scope, df reports.DashboardFilter) (*reports.Insights, error) {
	f.got = df
	return f.out, nil
}

func (f *fakeInsights) Invalidate(tenantID uuid.UUID) { f.invalidated = tenantID }

func dec(v int64) decimal.Decimal { return decimal.NewFromInt(v) }

func month(p string, collected int64, closed, signed int, sales int64) reports.MonthPoint {
	return reports.MonthPoint{Period: p, Collected: dec(collected), WorkClosed: closed, ContractsSigned: signed, SalesValue: dec(sales)}
}

// A 2025 estate year seen on 1 February 2026: the recap asks Insights for January to December,
// keeps only those months (the series reaches back a year), and takes the headline figures and
// the last-year comparison from the dashboard's own KPIs.
func TestBusinessRecap(t *testing.T) {
	nairobi, _ := time.LoadLocation("Africa/Nairobi")
	occ := decimal.RequireFromString("87.54")
	last := dec(90000)
	ins := &fakeInsights{out: &reports.Insights{
		Months: []reports.MonthPoint{
			month("2024-08", 999999, 50, 9, 999999), // last year: outside the range
			month("2025-03", 30000, 4, 1, 2500000),
			month("2025-08", 50000, 6, 0, 0),
			month("2025-12", 20000, 2, 2, 5000000),
		},
		KPIs: reports.InsightKPIs{
			Collected:      reports.KPI{Value: dec(100000), LastYear: &last},
			CollectionRate: reports.KPI{Value: decimal.RequireFromString("91.26")},
			OccupancyPct:   &occ,
		},
	}}
	tenant := func(context.Context, uuid.UUID) (string, string, map[string]any, error) {
		return "Africa/Nairobi", "KES", map[string]any{"label": "Estate year"}, nil
	}
	svc := NewService(ins, tenant, nil)
	svc.now = func() time.Time { return time.Date(2026, time.February, 1, 9, 0, 0, 0, nairobi) }
	tenantID := uuid.New()

	r, err := svc.Business(context.Background(), tenantID, reports.Scope{All: true}, 2025)
	if err != nil || r == nil {
		t.Fatalf("business: %v %v", r, err)
	}
	if ins.got.From != "2025-01" || ins.got.To != "2025-12" {
		t.Fatalf("asked Insights for %s to %s", ins.got.From, ins.got.To)
	}
	if !r.Final || r.Timezone != "Africa/Nairobi" || r.Label != "Estate year" {
		t.Fatalf("final %v timezone %s label %q (the tenant override sets the label)", r.Final, r.Timezone, r.Label)
	}
	c := map[string]recap.Card{}
	for _, card := range r.Cards {
		c[card.Key] = card
	}
	want := map[string]float64{
		"maskani_collected": 100000, "maskani_collection_rate": 91.3, "best_month": 50000,
		"maskani_requests_closed": 12, "maskani_contracts": 3, "maskani_sales_value": 7500000,
		"maskani_occupancy": 87.5, "maskani_growth": 100000,
	}
	for key, v := range want {
		if got, ok := c[key]; !ok || got.Value != v {
			t.Errorf("%s = %+v, want %v", key, got, v)
		}
	}
	if c["best_month"].Label != "August" || c["maskani_collected"].Unit != "KES" {
		t.Errorf("best month %+v collected %+v", c["best_month"], c["maskani_collected"])
	}
	if g := c["maskani_growth"]; g.ChangePct == nil || *g.ChangePct != 11.1 {
		t.Errorf("growth %+v", g)
	}

	// 2026 does not open until 1 December 2026.
	if r, err := svc.Business(context.Background(), tenantID, reports.Scope{All: true}, 2026); err != nil || r != nil {
		t.Fatalf("2026 on 1 February: %v %v", r, err)
	}

	svc.Refresh(tenantID)
	if ins.invalidated != tenantID {
		t.Fatal("refresh should drop the dashboard cache")
	}
}

// A year without collections, requests or sales has no cards, and today's occupancy alone does
// not make one.
func TestEmptyYear(t *testing.T) {
	occ := dec(80)
	ins := &fakeInsights{out: &reports.Insights{KPIs: reports.InsightKPIs{OccupancyPct: &occ}}}
	svc := NewService(ins, nil, nil)
	svc.now = func() time.Time { return time.Date(2026, time.February, 1, 9, 0, 0, 0, time.UTC) }
	r, err := svc.Business(context.Background(), uuid.New(), reports.Scope{All: true}, 2025)
	if err != nil || r == nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	if len(r.Cards) != 0 || len(r.Missing) != 1 || r.Missing[0].Reason != "no_activity" {
		t.Fatalf("empty year %+v", r)
	}
}
