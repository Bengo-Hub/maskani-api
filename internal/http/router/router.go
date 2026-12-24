// Package router builds the chi route table: platform middleware, tenant resolution, access, then
// per-route module gates and permissions (docs/architecture.md, request pipeline).
package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/maskani-api/internal/ent"
	"github.com/bengobox/maskani-api/internal/http/handlers"
	mw "github.com/bengobox/maskani-api/internal/http/middleware"
	"github.com/bengobox/maskani-api/internal/modules/audit"
	"github.com/bengobox/maskani-api/internal/modules/rbac"
	"github.com/bengobox/maskani-api/internal/modules/settings"
	"github.com/bengobox/maskani-api/internal/modules/tenant"
)

// Deps are the router's dependencies.
type Deps struct {
	Log            *zap.Logger
	Limiter        *ratelimit.Limiter
	Auth           *authclient.AuthMiddleware
	AllowedOrigins []string
	Ent            *ent.Client
	Audit          *audit.Service
	RBAC           *rbac.Service
	Settings       *settings.Service
	TenantSyncer   *tenant.Syncer
	H              *handlers.H
	Health         *handlers.Health
	// MediaFiles is objectstore's /media handler (nil when there is nothing to serve).
	MediaFiles http.Handler
	// InternalKey is the fleet INTERNAL_SERVICE_KEY sibling services present on /api/v1/internal.
	InternalKey string
	// TenantExport streams one tenant's rows for auth-api's SSO tenant backups (httpware/tenantexport).
	TenantExport http.Handler
}

// New returns the HTTP handler.
func New(d Deps) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(ratelimit.TrustedRealIP) // never chi RealIP: it trusts client-sent forwarding headers
	r.Use(httpware.RequestID)
	r.Use(httpware.Logging(d.Log))
	r.Use(httpware.Recover(d.Log))
	r.Use(httpware.BypassForStreaming(middleware.Timeout(60 * time.Second)))
	r.Use(httpware.CORS(httpware.StandardCORS(d.AllowedOrigins, "X-Device-Key")))
	if d.Limiter != nil {
		r.Use(d.Limiter.Middleware(ratelimit.IPKey, 300, time.Minute))
	}

	r.Get("/healthz", d.Health.Liveness)
	r.Get("/readyz", d.Health.Readiness)
	r.Get("/metrics", d.Health.Metrics)
	r.Get("/", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/v1/docs/", http.StatusFound) })
	r.Get("/v1/docs/*", docsHandler)

	// Estate and unit photos are on the public bucket (/media redirects their keys there); every
	// other upload is private and reached only through presigned links from /media/sign.
	if d.MediaFiles != nil {
		r.Handle("/media/*", http.StripPrefix("/media", d.MediaFiles))
	}

	h := d.H
	// Public market (showcase). Tighter limits; enquiries are rate limited hardest.
	r.Route("/api/v1/market", func(pr chi.Router) {
		if d.Limiter != nil {
			pr.Use(d.Limiter.Middleware(ratelimit.IPKey, 60, time.Minute))
		}
		pr.Get("/estates", h.PublicEstates)
		pr.Get("/estates/{slug}", h.PublicEstate)
		if d.Limiter != nil {
			pr.With(d.Limiter.Middleware(ratelimit.IPKey, 5, time.Minute)).Post("/enquiries", h.PublicEnquiry)
		} else {
			pr.Post("/enquiries", h.PublicEnquiry)
		}
	})

	// Public document check: the code printed on a document; IP limited against guessing.
	r.Route("/api/v1/public/documents", func(pr chi.Router) {
		if d.Limiter != nil {
			pr.Use(d.Limiter.Middleware(ratelimit.IPKey, 30, time.Minute))
		}
		pr.Get("/verify/{code}", h.VerifyDocument)
	})

	// Internal reads for sibling services (internal service key, no user token): the estate
	// residents notifications-api pages through when it sends a notice broadcast.
	r.Route("/api/v1/internal", func(ir chi.Router) {
		ir.Use(mw.RequireInternalKey(d.InternalKey))
		ir.Get("/residents/reach", h.InternalResidentsReach)
	})
	// Tenant export for auth-api's SSO tenant backups, behind the same internal key (refused when
	// no key is set).
	if d.TenantExport != nil {
		r.With(mw.RequireInternalKey(d.InternalKey)).Get("/api/v1/s2s/tenant-export", d.TenantExport.ServeHTTP)
	}
	// marketflow's erasure check: does any party still link a CRM contact (S2-8 review M-12).
	if d.Ent != nil {
		r.With(mw.RequireInternalKey(d.InternalKey)).Get("/api/v1/s2s/{tenant}/crm-links/{contactID}", handlers.CRMLinks(d.Ent, d.Log))
	}

	// Gate tablets authenticate with their device key.
	r.Route("/api/v1/gate", func(gr chi.Router) {
		gr.Use(h.DeviceAuth)
		if d.Limiter != nil {
			// A busy gate verifies a few codes a minute; 120 per device stops code guessing from a
			// stolen tablet key without slowing a real queue. Event batches are one call per sync.
			gr.With(d.Limiter.MiddlewareWith(ratelimit.ValueKey("device", deviceKeyHash),
				ratelimit.Options{Name: "gate-verify-device", Limit: 120, Window: time.Minute})).Post("/verify", h.DeviceVerify)
			gr.With(d.Limiter.MiddlewareWith(ratelimit.ValueKey("device", deviceKeyHash),
				ratelimit.Options{Name: "gate-events-device", Limit: 60, Window: time.Minute})).Post("/events", h.DeviceEvents)
		} else {
			gr.Post("/verify", h.DeviceVerify)
			gr.Post("/events", h.DeviceEvents)
		}
		gr.Get("/sync", h.DeviceSync)
		gr.Get("/units", h.DeviceUnits)
		gr.Get("/walk-ins/{id}", h.DeviceWalkIn)
		gr.Post("/walk-ins/{id}/resolve", h.DeviceResolveWalkIn)
		gr.Post("/walk-ins/{id}/ring", h.DeviceRingHost)
		gr.Get("/inside", h.DeviceInside)
		gr.Get("/visitors", h.DeviceVisitors)
		gr.Post("/incidents", h.DeviceIncident)
		// PIN guessing is throttled per device and per client IP (shared Redis limiter, all pods).
		if d.Limiter != nil {
			gr.With(
				d.Limiter.MiddlewareWith(ratelimit.ValueKey("device", deviceKeyHash), ratelimit.Options{Name: "gate-signon-device", Limit: 10, Window: time.Minute}),
				d.Limiter.MiddlewareWith(ratelimit.IPKey, ratelimit.Options{Name: "gate-signon-ip", Limit: 30, Window: time.Minute}),
			).Post("/sign-on", h.DeviceSignOn)
		} else {
			gr.Post("/sign-on", h.DeviceSignOn)
		}
	})

	r.Route("/api/v1/{tenant}/maskani", func(tr chi.Router) {
		tr.Use(mw.StreamQueryToken) // acts on GET .../stream only
		tr.Use(d.Auth.RequireAuth)
		// The whole module is closed to a tenant whose plan does not include maskani (reads too).
		tr.Use(authclient.RequireServiceAccess("maskani"))
		tr.Use(authclient.RequireActiveSubscriptionForMutationsWithGrace(7))
		tr.Use(httpware.TenantV2(httpware.TenantConfig{
			ClaimsExtractor: func(ctx context.Context) (string, string, bool, bool) {
				c, ok := authclient.ClaimsFromContext(ctx)
				if !ok {
					return "", "", false, false
				}
				return c.TenantID, c.GetTenantSlug(), c.IsPlatformOwner, true
			},
			URLParamFunc: chi.URLParam, URLParamName: "tenant", Required: true,
			// Enforced since 2026-11-13: a tenant that differs from the token's gets a 403.
			// The report-only run logged no mismatch, so no legitimate caller is refused.
			OnMismatch: func(r *http.Request, source, supplied, claimed string) {
				fields := []zap.Field{
					zap.String("source", source),
					zap.String("supplied", supplied),
					zap.String("claimed", claimed),
					zap.String("method", r.Method),
					zap.String("path", r.URL.Path),
				}
				if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
					fields = append(fields, zap.String("subject", c.Subject))
				}
				d.Log.Warn("tenant mismatch refused", fields...)
			},
		}))
		tr.Use(tenantSync(d))
		tr.Use(mw.ResolveAccess(d.Ent, d.RBAC, d.Log))
		tr.Use(mw.Audit(d.Audit)) // every successful staff write, after access is known
		mount(tr, d)
	})
	routes = r
	return r
}

// deviceKeyHash keys the sign-on limiter by device without putting the raw key in Redis.
func deviceKeyHash(r *http.Request) string {
	k := r.Header.Get("X-Device-Key")
	if k == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(k))
	return hex.EncodeToString(sum[:8])
}

// forgetAccess clears this pod's cached access facts once a change to staff, roles, invites or
// unit links has run, so the next request here sees it (other pods within their 30 second TTL).
func forgetAccess(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		mw.ForgetAccess()
	})
}

// userKey keys per-user limits by the signed-in user (resolved by ResolveAccess).
func userKey(r *http.Request) string {
	if a := mw.FromContext(r.Context()); a != nil && a.AuthUserID != uuid.Nil {
		return a.AuthUserID.String()
	}
	return ""
}

// tenantSync resolves slug to the auth-api UUID when TenantV2 left the id empty (platform owners
// visiting another tenant, S2S callers), and keeps the local projection current.
func tenantSync(d Deps) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			slug := httpware.GetTenantSlug(ctx)
			if slug == "" {
				slug = chi.URLParam(r, "tenant")
			}
			if id := httpware.GetTenantID(ctx); id == "" || slug != "" {
				if tid, err := d.TenantSyncer.SyncTenant(ctx, slug); err == nil && tid != uuid.Nil {
					if httpware.GetTenantID(ctx) == "" {
						ctx = context.WithValue(ctx, httpware.TenantIDKey, tid.String())
					}
				} else if err != nil {
					d.Log.Warn("tenant sync failed", zap.String("slug", slug), zap.Error(err))
				}
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func mount(r chi.Router, d Deps) {
	h := d.H
	perm := mw.RequirePermission
	mod := func(m string) func(http.Handler) http.Handler { return mw.RequireModule(d.Settings, m) }

	// Document downloads render PDFs from up to a thousand ledger rows: limited per user across pods.
	export := func(next http.Handler) http.Handler { return next }
	if d.Limiter != nil {
		export = d.Limiter.MiddlewareWith(ratelimit.ValueKey("user", userKey),
			ratelimit.Options{Name: "export-user", Limit: 20, Window: time.Minute})
	}

	r.Get("/auth/me", h.Me)
	r.Get("/platform/tenants", h.PlatformTenants)
	// Live change hints (SSE). The router's timeout already bypasses event streams.
	r.Get("/stream", h.Stream)
	if d.Limiter != nil {
		// Per signed-in user across every pod: uploads are heavy, signing is cheap but bulk.
		r.With(d.Limiter.MiddlewareWith(ratelimit.ValueKey("user", userKey),
			ratelimit.Options{Name: "media-upload-user", Limit: 30, Window: time.Minute})).Post("/media/upload", h.Media.Upload)
		r.With(d.Limiter.MiddlewareWith(ratelimit.ValueKey("user", userKey),
			ratelimit.Options{Name: "media-sign-user", Limit: 120, Window: time.Minute})).Post("/media/sign", h.Media.Sign)
	} else {
		r.Post("/media/upload", h.Media.Upload)
		r.Post("/media/sign", h.Media.Sign)
	}

	// Settings, users, catalogues.
	r.With(perm(rbac.PermSettingsView)).Get("/settings", h.GetSettings)
	r.With(perm(rbac.PermSettingsManage)).Put("/settings", h.UpdateSettings)
	r.With(perm(rbac.PermSettingsView)).Get("/settings/modules", h.GetModules)
	r.With(perm(rbac.PermSettingsManage)).Put("/settings/modules", h.SetModules)
	r.With(perm(rbac.PermSettingsManage)).Get("/audit-logs", h.ListAuditLogs)
	// Data subject requests: a copy, a correction or erasure, each with its legal deadline.
	r.Route("/privacy/requests", func(pr chi.Router) {
		pr.Use(perm(rbac.PermPrivacyManage))
		pr.Get("/", h.ListPrivacyRequests)
		pr.Post("/", h.CreatePrivacyRequest)
		pr.Post("/{id}/send-code", h.SendPrivacyCode)
		pr.Post("/{id}/verify", h.VerifyPrivacyRequest)
		pr.Post("/{id}/complete", h.CompletePrivacyRequest)
		pr.Post("/{id}/reject", h.RejectPrivacyRequest)
		pr.Post("/{id}/anonymise", h.AnonymisePrivacyRequest)
		pr.Get("/{id}/export", h.ExportPrivacyRequest)
	})
	// Central approvals: one inbox and one rule set for every workflow that needs sign-off. Acting
	// is checked inside the engine against the current step's role or permission.
	r.With(perm(rbac.PermBillingApprove, rbac.PermBillingVerify, rbac.PermWorksManage, rbac.PermSalesManage, rbac.PermSettingsView)).Get("/approvals", h.ListApprovals)
	r.With(perm(rbac.PermBillingApprove, rbac.PermBillingVerify, rbac.PermWorksManage, rbac.PermSalesManage)).Post("/approvals/{id}/approve", h.ApproveRequest)
	r.With(perm(rbac.PermBillingApprove, rbac.PermBillingVerify, rbac.PermWorksManage, rbac.PermSalesManage)).Post("/approvals/{id}/reject", h.RejectRequest)
	r.With(perm(rbac.PermSettingsView, rbac.PermBillingApprove)).Get("/approvals/rules", h.ListApprovalRules)
	r.With(perm(rbac.PermSettingsManage)).Post("/approvals/rules", h.CreateApprovalRule)
	r.With(perm(rbac.PermSettingsManage)).Put("/approvals/rules/{id}", h.UpdateApprovalRule)
	r.With(perm(rbac.PermSettingsManage)).Delete("/approvals/rules/{id}", h.DeleteApprovalRule)
	r.With(perm(rbac.PermSettingsView)).Get("/document-sequences", h.ListSequences)
	r.With(perm(rbac.PermSettingsManage)).Put("/document-sequences/{kind}", h.SaveSequence)
	// Documents: templates (documents.manage approves), issuing and the files of issued ones.
	r.With(perm(rbac.PermDocumentsView, rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Get("/document-templates", h.DocumentTemplates)
	r.With(perm(rbac.PermDocumentsManage)).Put("/document-templates/{kind}", h.SaveDocumentTemplate)
	r.With(perm(rbac.PermDocumentsManage)).Post("/document-templates/{kind}/approve", h.ApproveDocumentTemplate)
	r.With(perm(rbac.PermDocumentsIssue, rbac.PermDocumentsManage), export).Post("/documents", h.IssueDocument)
	r.With(perm(rbac.PermDocumentsView, rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Get("/documents", h.ListDocuments)
	r.With(perm(rbac.PermDocumentsView, rbac.PermDocumentsIssue, rbac.PermDocumentsManage), export).Get("/documents/{id}/file", h.DocumentFile)
	// Agreements: acceptance by code (at the office here, or in the portal) or a signed paper copy.
	r.With(perm(rbac.PermDocumentsView, rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Get("/documents/{id}/signatures", h.DocumentSignatures)
	r.With(perm(rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Post("/documents/{id}/send-code", h.SendDocumentCode)
	r.With(perm(rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Post("/documents/{id}/accept", h.AcceptDocumentAtOffice)
	r.With(perm(rbac.PermDocumentsIssue, rbac.PermDocumentsManage)).Post("/documents/{id}/signed-copy", h.RecordSignedCopy)
	r.Get("/catalogues/{kind}", h.Catalogue)
	// Settings managers edit any list; the people who use a list may add to it (CatalogueManagePerms).
	r.Put("/catalogues/{kind}/{code}", h.UpsertCatalogue)
	r.With(perm(rbac.PermUsersView)).Get("/users", h.ListUsers)
	r.With(perm(rbac.PermUsersView)).Get("/roles", h.ListRoles)
	r.With(perm(rbac.PermUsersManage)).Get("/roles/unused", h.ListUnusedRoles)
	r.With(perm(rbac.PermUsersView)).Get("/permissions", h.ListPermissions)
	r.With(perm(rbac.PermUsersManage)).Post("/roles", h.CreateRole)
	r.With(perm(rbac.PermUsersManage)).Post("/roles/customize", h.CustomizeRole)
	r.With(perm(rbac.PermUsersManage)).Put("/roles/{id}", h.UpdateRole)
	r.With(perm(rbac.PermUsersManage)).Delete("/roles/{id}", h.DeleteRole)
	r.With(perm(rbac.PermUsersManage), forgetAccess).Post("/users/invite", h.InviteStaff)
	r.With(perm(rbac.PermUsersManage), forgetAccess).Put("/users/{id}/roles", h.SetUserRoles)
	r.With(perm(rbac.PermUsersManage), forgetAccess).Put("/users/{id}/status", h.SetUserStatus)

	// Register.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModProperties))
		g.With(perm(rbac.PermPropertiesView)).Get("/properties", h.ListProperties)
		g.With(perm(rbac.PermPropertiesManage)).Post("/properties", h.CreateProperty)
		g.With(perm(rbac.PermPropertiesView)).Get("/properties/{id}", h.GetProperty)
		g.With(perm(rbac.PermPropertiesManage)).Patch("/properties/{id}", h.UpdateProperty)
		g.With(perm(rbac.PermPropertiesManage)).Post("/properties/{id}/blocks", h.CreateBlock)
		g.With(perm(rbac.PermUsersView)).Get("/properties/{id}/staff", h.ListStaff)
		g.With(perm(rbac.PermUsersManage), forgetAccess).Post("/properties/{id}/staff", h.AssignStaff)
		g.With(perm(rbac.PermUsersManage), forgetAccess).Delete("/staff-assignments/{id}", h.RemoveStaff)
		g.With(perm(rbac.PermUnitsView)).Get("/units", h.ListUnits)
		g.With(perm(rbac.PermUnitsManage)).Post("/units", h.CreateUnit)
		g.With(perm(rbac.PermUnitsView)).Get("/units/{id}", h.GetUnit)
		g.With(perm(rbac.PermUnitsManage)).Patch("/units/{id}", h.UpdateUnit)
		g.With(perm(rbac.PermPartiesManage), forgetAccess).Post("/units/{id}/parties", h.LinkParty)
		g.With(perm(rbac.PermPartiesManage)).Post("/units/{id}/vehicles", h.AddVehicle)
		g.With(perm(rbac.PermPartiesManage), forgetAccess).Post("/unit-parties/{id}/end", h.EndLink)
		g.With(perm(rbac.PermPartiesManage), forgetAccess).Post("/units/{id}/transfer", h.TransferUnit)
		g.With(perm(rbac.PermPartiesView)).Get("/parties", h.ListParties)
		g.With(perm(rbac.PermPartiesManage)).Post("/parties", h.CreateParty)
		g.With(perm(rbac.PermPartiesView)).Get("/parties/{id}", h.GetParty)
		g.With(perm(rbac.PermPartiesManage)).Patch("/parties/{id}", h.UpdateParty)
		g.With(perm(rbac.PermPartiesManage), forgetAccess).Post("/parties/{id}/invite", h.InviteParty)
		// CSV import of units and owners: validate first, then commit in the background.
		g.With(perm(rbac.PermImportsRun)).Get("/imports/template", h.ImportTemplate)
		g.With(perm(rbac.PermImportsRun)).Get("/imports", h.ListImports)
		g.With(perm(rbac.PermImportsRun)).Post("/imports", h.CreateImport)
		g.With(perm(rbac.PermImportsRun)).Get("/imports/{id}", h.GetImport)
		g.With(perm(rbac.PermImportsRun)).Post("/imports/{id}/commit", h.CommitImport)
	})

	// Billing and collections.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModBilling))
		g.With(perm(rbac.PermBillingView)).Get("/funds", h.ListFunds)
		g.With(perm(rbac.PermBillingManage)).Patch("/funds/{id}", h.UpdateFund)
		g.With(perm(rbac.PermBillingView)).Get("/charge-types", h.ListCharges)
		g.With(perm(rbac.PermBillingManage)).Get("/charge-types/catalogue", h.ChargeCatalogue)
		g.With(perm(rbac.PermBillingManage)).Post("/charge-types", h.CreateCharge)
		g.With(perm(rbac.PermBillingManage)).Post("/charge-types/enable", h.EnableCharge)
		g.With(perm(rbac.PermBillingManage)).Patch("/charge-types/{id}", h.UpdateCharge)
		g.With(perm(rbac.PermBillingManage)).Post("/charge-types/{id}/rates", h.AddRate)
		g.With(perm(rbac.PermBillingRun)).Post("/billing-runs/preview", h.PreviewRun)
		g.With(perm(rbac.PermBillingRun)).Post("/billing-runs", h.IssueRun)
		g.With(perm(rbac.PermBillingView)).Get("/billing-schedule", h.BillingSchedule)
		g.With(perm(rbac.PermBillingManage)).Put("/billing-schedule", h.SaveBillingSchedule)
		g.With(perm(rbac.PermBillingRun)).Post("/billing-schedule/approve", h.ApproveScheduledRun)
		g.With(perm(rbac.PermBillingView)).Get("/billing-runs", h.ListRuns)
		g.With(perm(rbac.PermBillingView)).Get("/billing-runs/{id}", h.GetRun)
		g.With(perm(rbac.PermBillingView)).Get("/billing-runs/{id}/lines", h.RunLines)
		g.With(perm(rbac.PermBillingRun)).Post("/billing-runs/{id}/retry", h.RetryRun)
		g.With(perm(rbac.PermBillingView)).Get("/unit-accounts", h.ListAccounts)
		g.With(perm(rbac.PermBillingView)).Get("/unit-accounts/{id}/statement", h.Statement)
		g.With(perm(rbac.PermBillingView), export).Get("/unit-accounts/{id}/statement/export", h.StatementExport)
		g.With(perm(rbac.PermBillingCollect)).Post("/unit-accounts/{id}/pay", h.StaffPay)
		g.With(perm(rbac.PermBillingCollect)).Get("/collections/suspense", h.Suspense)
		g.With(perm(rbac.PermBillingCollect)).Get("/collections/call-list", h.CallList)
		g.With(perm(rbac.PermBillingView)).Get("/unit-accounts/{id}/collections", h.AccountCollections)
		g.With(perm(rbac.PermBillingCollect)).Post("/unit-accounts/{id}/collection-notes", h.AddCollectionNote)
		g.With(perm(rbac.PermBillingCollect)).Put("/unit-accounts/{id}/payment-plan", h.SetPaymentPlan)
		g.With(perm(rbac.PermBillingCollect)).Delete("/unit-accounts/{id}/payment-plan", h.CancelPaymentPlan)
		// Manual payments: staff record, reviewers (billing.verify) approve or reject.
		g.With(perm(rbac.PermBillingCollect)).Post("/unit-accounts/{id}/manual-payments", h.SubmitManualPayment)
		g.With(perm(rbac.PermBillingCollect)).Post("/collections/bank-lines", h.ImportBankLines)
		g.With(perm(rbac.PermBillingCollect, rbac.PermBillingVerify)).Get("/collections/manual-payments", h.ListManualPayments)
		g.With(perm(rbac.PermBillingVerify)).Post("/manual-payments/{id}/approve", h.ApproveManualPayment)
		g.With(perm(rbac.PermBillingVerify)).Post("/manual-payments/{id}/reject", h.RejectManualPayment)
		// Credit notes and waivers: finance asks (billing.adjust), approvers decide by the amount rule.
		g.With(perm(rbac.PermBillingAdjust)).Post("/unit-accounts/{id}/adjustments", h.RequestAdjustment)
		g.With(perm(rbac.PermBillingAdjust, rbac.PermBillingApprove)).Get("/collections/adjustments", h.ListAdjustments)
		g.With(perm(rbac.PermBillingApprove)).Post("/adjustments/{id}/approve", h.ApproveAdjustment)
		g.With(perm(rbac.PermBillingApprove)).Post("/adjustments/{id}/reject", h.RejectAdjustment)
		// Bill queries from residents: finance answers.
		g.With(perm(rbac.PermBillingView)).Get("/collections/bill-queries", h.ListBillQueries)
		g.With(perm(rbac.PermBillingAdjust, rbac.PermBillingManage)).Post("/bill-queries/{id}/answer", h.AnswerBillQuery)
		g.With(perm(rbac.PermBillingCollect)).Post("/collections/suspense/{trans_id}/assign", h.AssignSuspense)
		g.With(perm(rbac.PermReportsView)).Get("/reports/arrears", h.Arrears)
		g.With(perm(rbac.PermReportsView), perm(rbac.PermReportsExport), export).Get("/reports/arrears/export", h.ArrearsExport)
	})

	// Utilities.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModUtilities))
		g.With(perm(rbac.PermUtilitiesView, rbac.PermUtilitiesRead)).Get("/meters", h.ListMeters)
		g.With(perm(rbac.PermUtilitiesManage)).Post("/meters", h.CreateMeter)
		g.With(perm(rbac.PermUtilitiesRead)).Get("/reading-rounds/{period}", h.GetRound)
		g.With(perm(rbac.PermUtilitiesRead)).Post("/meters/{id}/readings", h.RecordReading)
		g.With(perm(rbac.PermUtilitiesManage)).Post("/meters/{id}/estimate", h.EstimateReading)
		g.With(perm(rbac.PermUtilitiesManage)).Post("/meters/{id}/replace", h.ReplaceMeter)
		g.With(perm(rbac.PermUtilitiesRead)).Post("/properties/{id}/readings/batch", h.RecordReadingBatch)
		g.With(perm(rbac.PermUtilitiesManage)).Post("/meter-readings/{id}/verify", h.VerifyReading)
		g.With(perm(rbac.PermUtilitiesView)).Get("/water-balance", h.WaterBalance)
		g.With(perm(rbac.PermUtilitiesView), perm(rbac.PermReportsExport), export).Get("/water-balance/export", h.WaterBalanceExport)
	})

	// Sales.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModSales))
		g.With(perm(rbac.PermSalesView)).Get("/price-lists", h.ListPriceLists)
		g.With(perm(rbac.PermSalesManage)).Post("/price-lists", h.CreatePriceList)
		g.With(perm(rbac.PermSalesView)).Get("/availability", h.Availability)
		g.With(perm(rbac.PermSalesView)).Get("/reservations", h.ListReservations)
		g.With(perm(rbac.PermSalesManage)).Post("/reservations", h.Reserve)
		g.With(perm(rbac.PermSalesView)).Get("/sale-contracts", h.ListContracts)
		g.With(perm(rbac.PermSalesManage)).Post("/sale-contracts", h.CreateContract)
		g.With(perm(rbac.PermSalesView)).Get("/sale-contracts/{id}", h.GetContract)
		g.With(perm(rbac.PermSalesManage)).Post("/sale-contracts/{id}/activate", h.ActivateContract)
		// A new payment plan: proposed, approved on the central engine, then accepted by the buyer.
		g.With(perm(rbac.PermSalesManage)).Post("/sale-contracts/{id}/restructure", h.ProposeRestructure)
		g.With(perm(rbac.PermSalesView)).Get("/sale-contracts/{id}/schedules", h.ContractSchedules)
		g.With(perm(rbac.PermSalesManage)).Post("/schedules/{id}/send-code", h.SendPlanCode)
		g.With(perm(rbac.PermSalesManage)).Post("/schedules/{id}/accept", h.AcceptPlanWithCode)
		// Handover of a fully paid unit, then title.
		g.With(perm(rbac.PermSalesManage)).Post("/sale-contracts/{id}/handover", h.StartHandover)
		g.With(perm(rbac.PermSalesManage)).Patch("/handovers/{id}", h.UpdateHandover)
		g.With(perm(rbac.PermSalesManage)).Post("/handovers/{id}/complete", h.CompleteHandover)
		g.With(perm(rbac.PermSalesView)).Get("/sale-contracts/{id}/title", h.ContractTitle)
		g.With(perm(rbac.PermSalesManage)).Put("/sale-contracts/{id}/title/{stage}", h.SetTitleStage)
		g.With(perm(rbac.PermSalesManage)).Post("/instalments/{id}/release", h.ReleaseMilestone)
		g.With(perm(rbac.PermReportsView, rbac.PermSalesView)).Get("/reports/sales-position", h.SalesPosition)
		g.With(perm(rbac.PermSalesView)).Get("/enquiries", h.ListEnquiries)
		g.With(perm(rbac.PermSalesManage)).Patch("/enquiries/{id}", h.UpdateEnquiry)
	})

	// Works and vendors.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModMaintenance))
		g.With(perm(rbac.PermWorksView)).Get("/work-orders", h.ListWorkOrders)
		g.With(perm(rbac.PermWorksManage)).Post("/work-orders", h.CreateWorkOrder)
		g.With(perm(rbac.PermWorksView)).Get("/work-orders/{id}", h.GetWorkOrder)
		g.With(perm(rbac.PermWorksManage)).Post("/work-orders/{id}/actions", h.ActWorkOrder)
	})

	// ERP staff for the work order and staff pickers; the handler checks the plan includes ERP.
	r.With(perm(rbac.PermWorksManage, rbac.PermUsersManage)).Get("/erp/employees", h.ERPEmployees)

	// Vendors (service providers module).
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModProviders))
		g.With(perm(rbac.PermVendorsView)).Get("/vendors", h.ListVendors)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendors", h.CreateVendor)
		g.With(perm(rbac.PermVendorsManage)).Get("/vendors/treasury-lookup", h.TreasuryVendorLookup)
		g.With(perm(rbac.PermVendorsView)).Get("/vendors/{id}", h.GetVendor)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendors/{id}/documents", h.AddVendorDocument)
		g.With(perm(rbac.PermVendorsManage)).Put("/vendors/{id}/treasury", h.LinkTreasuryVendor)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendors/{id}/contracts", h.CreateVendorContract)
		g.With(perm(rbac.PermVendorsManage)).Put("/vendor-contracts/{id}", h.UpdateVendorContract)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendor-contracts/{id}/terminate", h.TerminateVendorContract)
		// Visit plans under a contract, the visits they produce, and preventive maintenance plans.
		g.With(perm(rbac.PermVendorsView, rbac.PermWorksView)).Get("/vendor-contracts/{id}/schedules", h.ContractVisitPlans)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendor-contracts/{id}/schedules", h.CreateVisitPlan)
		g.With(perm(rbac.PermVendorsManage)).Put("/service-schedules/{id}", h.UpdateVisitPlan)
		g.With(perm(rbac.PermVendorsView, rbac.PermWorksView)).Get("/service-visits", h.ListServiceVisits)
		g.With(perm(rbac.PermWorksManage, rbac.PermVendorsManage)).Post("/service-visits/{id}/record", h.RecordServiceVisit)
		g.With(perm(rbac.PermWorksView)).Get("/maintenance-schedules", h.ListMaintenancePlans)
		g.With(perm(rbac.PermWorksManage)).Post("/maintenance-schedules", h.CreateMaintenancePlan)
		g.With(perm(rbac.PermWorksManage)).Put("/maintenance-schedules/{id}", h.UpdateMaintenancePlan)
		// Vendor invoices: recorded as issued, checked against contract and visits, approved on the
		// central engine (module vendor_bill), then billed and paid in treasury.
		g.With(perm(rbac.PermVendorsView, rbac.PermWorksView)).Get("/vendor-invoices", h.ListVendorInvoices)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendor-invoices", h.CreateVendorInvoice)
		g.With(perm(rbac.PermVendorsView, rbac.PermWorksView)).Get("/vendor-invoices/{id}/check", h.CheckVendorInvoice)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendor-invoices/{id}/decide", h.DecideVendorInvoice)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendor-invoices/{id}/cancel", h.CancelVendorInvoice)
		g.With(perm(rbac.PermVendorsManage)).Post("/vendors/{id}/personnel", h.AddPersonnel)
		g.With(perm(rbac.PermVendorsManage)).Put("/vendors/{id}/personnel/{pid}/pin", h.SetPersonnelPIN)
	})

	// Gate (staff side).
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModGate))
		g.With(perm(rbac.PermGateManage)).Post("/gate/devices", h.RegisterDevice)
		g.With(perm(rbac.PermGateManage)).Get("/gate/devices", h.ListDevices)
		g.With(perm(rbac.PermGateManage)).Post("/gate/devices/{id}/revoke", h.RevokeDevice)
		g.With(perm(rbac.PermGateView)).Get("/gate/events", h.ListGateEvents)
		g.With(perm(rbac.PermGateView)).Get("/gate/inside", h.GateInside)
		g.With(perm(rbac.PermGateView)).Get("/visitor-passes", h.ListPasses)
		g.With(perm(rbac.PermGatePasses, rbac.PermGateManage)).Post("/visitor-passes", h.StaffCreatePass)
		g.With(perm(rbac.PermGateView)).Get("/visitor-passes/{id}", h.GetPass)
		g.With(perm(rbac.PermGatePasses, rbac.PermGateManage)).Post("/visitor-passes/{id}/cancel", h.StaffCancelPass)
		g.With(perm(rbac.PermGateView)).Get("/incidents", h.ListIncidents)
		g.With(perm(rbac.PermGateView)).Get("/incidents/{id}", h.GetIncident)
		g.With(perm(rbac.PermGateView)).Post("/incidents", h.ReportIncident)
	})

	// Communication and reports.
	r.Group(func(g chi.Router) {
		g.Use(mod(settings.ModCommunication))
		g.With(perm(rbac.PermNoticesView, rbac.PermNoticesManage)).Get("/notices", h.ListNotices)
		g.With(perm(rbac.PermNoticesManage)).Post("/notices", h.CreateNotice)
		g.With(perm(rbac.PermNoticesManage)).Post("/notices/{id}/send", h.SendNotice)
		g.With(perm(rbac.PermNoticesView, rbac.PermNoticesManage)).Get("/notices/{id}/deliveries", h.NoticeDeliveries)
	})
	r.With(perm(rbac.PermReportsView)).Get("/reports/dashboard", h.Dashboard)
	r.With(perm(rbac.PermReportsView)).Get("/reports/insights", h.Insights)
	r.With(perm(rbac.PermReportsView)).Get("/reports/catalog", h.ReportCatalog)
	// Every report in the registry: its table and its download, by id.
	r.With(perm(rbac.PermReportsView)).Get("/reports/{id}/table", h.ReportTable)
	r.With(perm(rbac.PermReportsView), perm(rbac.PermReportsExport), export).Get("/reports/{id}/export", h.ReportExport)
	r.With(perm(rbac.PermReportsView), perm(rbac.PermReportsExport), export).Get("/reports/insights/export", h.PerformanceExport)
	r.Get("/reports/role-summary", h.RoleSummary) // any staff; panels filtered by role on screen
	// Year in Review: free on every plan, for the people who see the dashboard.
	if h.Recap != nil {
		r.With(perm(rbac.PermReportsView)).Get("/recap", h.GetRecap)
		r.With(perm(rbac.PermReportsView)).Get("/recap/launcher", h.GetRecapLauncher)
		r.With(perm(rbac.PermReportsView)).Post("/recap/refresh", h.RefreshRecap)
	}

	// Portal: scoped by the caller's own unit links.
	r.Route("/me", func(m chi.Router) {
		m.Use(mw.RequirePortalUser)
		m.Get("/units", h.MyUnits)
		m.Get("/accounts/{id}/statement", h.MyStatement)
		m.With(export).Get("/accounts/{id}/statement/export", h.MyStatementExport)
		m.Post("/accounts/{id}/pay", h.MyPay)
		m.Post("/accounts/{id}/manual-payments", h.MySubmitManualPayment)
		m.Post("/accounts/{id}/bill-queries", h.MyRaiseBillQuery)
		m.Get("/bill-queries", h.MyBillQueries)
		m.Get("/purchase", h.MyPurchase)
		m.Post("/plans/{id}/accept", h.MyAcceptPlan)
		m.Get("/passes", h.MyPasses)
		m.Post("/passes", h.MyCreatePass)
		m.Post("/passes/{id}/cancel", h.MyCancelPass)
		m.Get("/requests", h.MyRequests)
		m.Post("/requests", h.MyCreateRequest)
		m.Post("/requests/{id}/actions", h.MyRequestAction)
		m.Get("/notices", h.MyNotices)
		m.Get("/terms", h.MyTermsHistory)
		m.Get("/privacy-requests", h.MyPrivacyRequests)
		m.Post("/privacy-requests", h.MyCreatePrivacyRequest)
		m.Get("/privacy-requests/{id}/export", h.MyPrivacyExport)
		m.Post("/terms/accept", h.MyAcceptTerms)
		m.Post("/walk-ins/{id}/decide", h.MyDecideWalkIn)
		m.Get("/documents", h.MyDocuments)
		m.Get("/units/{id}/household", h.MyHousehold)
		m.Post("/units/{id}/household", h.MyAddHousehold)
		m.Post("/units/{id}/household/{link}/end", h.MyEndHousehold)
		m.Post("/units/{id}/vehicles", h.MyAddVehicle)
		m.Post("/units/{id}/vehicles/{vehicle}/remove", h.MyRemoveVehicle)
		m.With(export).Get("/documents/{id}/file", h.MyDocumentFile)
		m.Post("/documents/{id}/send-code", h.MySendDocumentCode)
		m.Post("/documents/{id}/accept", h.MyAcceptDocument)
	})
}
