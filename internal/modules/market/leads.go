package market

import (
	"context"
	"time"

	"github.com/Bengo-Hub/shared-service-client/crm"
	"go.uber.org/zap"

	"github.com/bengobox/maskani-api/internal/ent"
	"github.com/bengobox/maskani-api/internal/ent/enquiry"
	"github.com/bengobox/maskani-api/internal/ent/property"
	"github.com/bengobox/maskani-api/internal/platform/tenantguard"
)

// MarketFlow owns leads (owner, 2026-11-24). A marketplace enquiry stays here as the property
// workflow record (unit, viewing, status, encrypted phone) and its person is a MarketFlow lead of
// the tenant: the enquiry keeps the lead id in crm_lead_id. A person who enquires again stays one
// lead there, with each enquiry recorded on it.

// LeadSink is the MarketFlow lead API (shared-service-client crm.Client).
type LeadSink interface {
	CaptureLead(ctx context.Context, in crm.LeadInput) (crm.Lead, error)
}

// WithLeads sets where enquiries go as leads; nil keeps them local only.
func (s *Service) WithLeads(l LeadSink) *Service {
	s.leads = l
	return s
}

// leadSource is the lead source MarketFlow records for a marketplace enquiry.
const leadSource = "property_enquiry"

// captureLead sends one enquiry to MarketFlow and stores the lead id. Errors are logged only:
// the enquiry is saved either way and SyncEnquiryLeads retries.
func (s *Service) captureLead(ctx context.Context, e *ent.Enquiry, phone, estate string) {
	if s.leads == nil || e.CrmLeadID != "" {
		return
	}
	first, last := crm.SplitName(e.Name)
	cctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	lead, err := s.leads.CaptureLead(cctx, crm.LeadInput{
		TenantID: e.TenantID, Source: leadSource, ServiceOrigin: "maskani-api",
		Phone: phone, Email: e.Email, FirstName: first, LastName: last,
		Interest: string(e.Interest) + " at " + estate,
		Metadata: map[string]any{
			"maskani_enquiry_id": e.ID.String(),
			"property_id":        e.PropertyID.String(),
			"preferred_contact":  string(e.PreferredContact),
			"message":            e.Message,
			"consent_to_share":   e.ConsentToShare,
		},
	})
	if err != nil {
		s.log.Warn("enquiry lead not sent to MarketFlow", zap.String("enquiry", e.ID.String()), zap.Error(err))
		return
	}
	if err := s.client.Enquiry.UpdateOneID(e.ID).SetCrmLeadID(lead.ID.String()).Exec(ctx); err != nil {
		s.log.Warn("enquiry lead id not saved", zap.String("enquiry", e.ID.String()), zap.Error(err))
	}
}

// SyncEnquiryLeads sends the enquiries of the last week that have no MarketFlow lead yet (a
// failed send), at most limit of them. It returns how many it tried.
func (s *Service) SyncEnquiryLeads(ctx context.Context, limit int) int {
	if s.leads == nil {
		return 0
	}
	sys := tenantguard.System(ctx)
	rows, err := s.client.Enquiry.Query().
		Where(enquiry.Or(enquiry.CrmLeadIDIsNil(), enquiry.CrmLeadID("")), enquiry.CreatedAtGTE(time.Now().Add(-7*24*time.Hour))).
		Limit(limit).All(sys)
	if err != nil {
		s.log.Warn("enquiries without a lead not read", zap.Error(err))
		return 0
	}
	for _, e := range rows {
		tctx := tenantguard.With(ctx, e.TenantID)
		phone := ""
		if e.PhoneEnc != "" {
			phone, _ = s.box.Decrypt(e.PhoneEnc)
		}
		estate := ""
		if p, err := s.client.Property.Query().Where(property.ID(e.PropertyID)).Only(tctx); err == nil {
			estate = p.Name
		}
		s.captureLead(tctx, e, phone, estate)
	}
	return len(rows)
}

// RunEnquiryLeadSync retries failed sends every 15 minutes until ctx ends.
func (s *Service) RunEnquiryLeadSync(ctx context.Context) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.SyncEnquiryLeads(ctx, 100)
		}
	}
}
