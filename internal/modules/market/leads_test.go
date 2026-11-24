package market

import (
	"context"
	"testing"

	"github.com/Bengo-Hub/shared-service-client/crm"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/maskani-api/internal/ent"
	"github.com/bengobox/maskani-api/internal/ent/enquiry"
)

type fakeSink struct{ got []crm.LeadInput }

func (f *fakeSink) CaptureLead(_ context.Context, in crm.LeadInput) (crm.Lead, error) {
	f.got = append(f.got, in)
	return crm.Lead{ID: uuid.New()}, nil
}

// An enquiry that already has its lead id is never sent again; without a sink nothing is sent.
func TestCaptureLeadSkipsLinkedEnquiry(t *testing.T) {
	sink := &fakeSink{}
	s := (&Service{log: zap.NewNop()}).WithLeads(sink)
	s.captureLead(context.Background(), &ent.Enquiry{CrmLeadID: "already"}, "0712345678", "Shaba Village")
	if len(sink.got) != 0 {
		t.Fatalf("sent %d", len(sink.got))
	}
	if (&Service{log: zap.NewNop()}).SyncEnquiryLeads(context.Background(), 10) != 0 {
		t.Fatal("no sink, nothing to sync")
	}
}

// The lead carries the enquiry's person, the property workflow references and the consent.
func TestCaptureLeadInput(t *testing.T) {
	sink := &fakeSink{}
	s := (&Service{log: zap.NewNop()}).WithLeads(sink)
	e := &ent.Enquiry{ID: uuid.New(), TenantID: uuid.New(), PropertyID: uuid.New(), Name: "Amina Wanjiru", Email: "a@example.com",
		Interest: enquiry.InterestRent, PreferredContact: enquiry.PreferredContactWhatsapp, ConsentToShare: true, Message: "Is B07 free?"}
	func() {
		defer func() { _ = recover() }() // saving the id needs a database; the send is what is checked
		s.captureLead(context.Background(), e, "0712345678", "Shaba Village")
	}()
	if len(sink.got) != 1 {
		t.Fatalf("sent %d", len(sink.got))
	}
	in := sink.got[0]
	if in.Source != "property_enquiry" || in.FirstName != "Amina" || in.LastName != "Wanjiru" || in.Phone != "0712345678" ||
		in.Metadata["maskani_enquiry_id"] != e.ID.String() || in.Metadata["consent_to_share"] != true || in.Interest != "rent at Shaba Village" {
		t.Fatalf("lead input %+v", in)
	}
}
