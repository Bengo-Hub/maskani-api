# maskani-api integrations

All service-to-service calls send `X-API-Key: ${INTERNAL_SERVICE_KEY}` plus `X-Tenant-ID` (an API key
alone never identifies a tenant). Base URLs come from config and default to in-cluster DNS in k8s.
Every outbound write carries an `Idempotency-Key`.

| Variable | In-cluster value |
|---|---|
| `AUTH_SERVICE_URL` | `https://sso.codevertexafrica.com` (JWKS and OIDC, same as hospital-api) |
| `AUTH_API_URL` | `http://auth-api.auth.svc.cluster.local:4000` (S2S member and role calls) |
| `TREASURY_SERVICE_URL` | `http://treasury-api.treasury.svc.cluster.local:4000` |
| `ERP_SERVICE_URL` | `http://erp-api.erp.svc.cluster.local:80` |
| `NOTIFICATIONS_SERVICE_URL` | `http://notifications-api.notifications.svc.cluster.local:4000` |
| `SUBSCRIPTION_BASE_URL` | `http://subscription-api.subscriptions.svc.cluster.local:4000` |

Hostnames and ports were checked against `devops-k8s/apps/*/values.yaml` on 2026-10-07 (erp-api's
service listens on 80, the others on 4000). Re-check there before changing them.

The 2026-10-09 audit found that the Go defaults in `internal/config/config.go` still point at the
public `*.codevertexafrica.com` hosts, which go through Cloudflare when a variable is missing. Wave 1a
changes the defaults to the in-cluster names above (`s2s-cloudflare-loopback-fleetwide-fix`). The
tenant syncer also moves from a raw `net/http` client to shared-service-client.

## Documents (shared report engine)

Statements and report downloads render on `github.com/Bengo-Hub/reports` (v0.1.0), the single copy
of the report engine that pos-api, inventory-api and treasury-api each carried. `internal/modules/docs`
maps Maskani data into its `Report` model; the engine renders PDF, CSV and Excel. Branding comes
from auth-api's tenant record through the shared Redis tenant cache (`cache.GetTenantDetails`,
in-cluster `AUTH_API_URL`): name, primary colour, logo (fetched once and kept 30 minutes in memory),
phone, email and address. The provider footer is on unless the tenant's settings metadata sets
`provider_footer_enabled` to false. Downloads send `Cache-Control: private, no-store`.

## auth-api

| Use | Call |
|---|---|
| Staff sign-in | SSO (OIDC + PKCE), client `maskani-ui`; JWT validated through JWKS |
| Owner, occupant, vendor supervisor sign-in | `POST /api/v1/auth/phone/otp/request` then `/verify` with `{tenant_slug, phone, client_id}`; returns the standard token pair. The code goes by email when the member has one, else WhatsApp; `channel: "whatsapp"` forces WhatsApp. Works only for parties already invited (`POST /parties/{id}/invite`) |
| Create or link a customer user | `POST /api/v1/s2s/tenants/{tenant_id}/members` with phone, name, role; returns the real user ID stored on `parties.auth_user_id` |
| Property as branch | Properties are auth-api outlets: `POST /api/v1/tenants/{slug}/outlets` on create; local projection kept by `auth.outlet.created/updated/archived` |
| Roles | Push the maskani role catalogue to `POST /api/v1/s2s/roles/sync` (idempotent); see "Role sync to the SSO" below |
| Tenant lookup | `GET /api/v1/tenants/by-slug/{slug}`, `/by-id/{id}` through the tenant syncer |
| Events consumed | `auth.tenant.created`, `auth.outlet.*`, `auth.user.*`, `auth.apikey.changed` (broadcast) |

Phone OTP rules: codes hashed, 5 minute expiry, rate limited per phone and per IP, delivered on
WhatsApp through notifications-api (`auth_otp` template). Built in auth-api dd2080c. Only a phone already linked to a tenant member can
request a code, so the endpoint cannot be used to enumerate or create accounts.

### Role sync to the SSO (2026-12-03)

- At every start, in the background, `internal/rolesync` pushes the seeded roles to auth-api
  (`AUTH_API_URL`, `X-API-Key: INTERNAL_SERVICE_KEY`) as one complete catalogue, scope `maskani`,
  with each role's permission codes. Failures retry with exponential backoff and jitter (6 attempts,
  15 s per call, delays capped at 2 minutes), then give up with an error log; startup never waits.
- Codes in auth are the `maskani_*` aliases `rbac.MapSSORole` maps back: `maskani_admin`,
  `maskani_manager`, `maskani_finance`, `maskani_sales`, `maskani_caretaker`, `maskani_security`,
  `maskani_viewer`, and the customer roles `maskani_owner`, `maskani_occupant`, `maskani_vendor`,
  `maskani_guard` (flagged `customer`).
- An estate's custom roles and customised copies stay in Maskani: auth role codes are global. The
  seeded roles change only with a deploy, so the startup push keeps auth current.
- `GET /roles/unused` (users.manage) is a read-only clean-up report of the estate's own roles that
  nobody holds. Seeded roles are never listed and nothing is deleted.

## treasury-api

### Invoices

`POST /api/v1/s2s/{tenant}/invoices`

```json
{
  "customer_name": "Jane Wanjiru",
  "customer_phone": "254712345678",
  "invoice_type": "standard",
  "invoice_date": "2026-11-01T00:00:00Z",
  "due_date": "2026-11-10T00:00:00Z",
  "currency": "KES",
  "reference_type": "maskani_bill",
  "reference_id": "<billing run line id>",
  "settlement_account_id": "<fund bank account id>",
  "lines": [{ "description": "Service charge, 3 bedroom", "item_sku": "SERVICE_CHARGE", "item_type": "service", "quantity": 1, "unit_price": 4500 }],
  "metadata": { "account_ref": "B07", "unit_account_id": "<unit account id>", "fund": "estate", "period": "2026-11", "source_service": "maskani" }
}
```

- Reference types: `maskani_bill` (run line id), `maskani_instalment` (instalment id). The account
  link is `metadata.account_ref`, which treasury's allocator and account ledger filter on (GIN index).
- `treasury.Client.IssueInvoice` creates then sends. treasury creates S2S invoices as drafts, and only
  `POST /invoices/{id}/send` moves one to `sent`, posts it to the GL, projects AR and makes it
  eligible for allocation. `treasury.invoice_sent` is also emitted on send.
- Idempotency: a retry first checks `GET /api/v1/s2s/{tenant}/invoices/by-reference` and sends only a
  draft, so a retried line never issues or posts twice. maskani stores `invoice_id` on the run line or
  instalment.
- Credit notes: `POST /invoices/{id}/create-credit-note` (behind maskani approval rules).

### Payments

`POST /api/v1/s2s/{tenant}/payments/intents`

```json
{
  "reference_type": "account_payment",
  "reference_id": "MSK-PAY-<account id prefix>-<attempt key>",
  "payment_method": "mpesa",
  "amount": 6450,
  "currency": "KES",
  "phone_number": "254712345678",
  "source_service": "maskani",
  "outlet_id": "<property outlet id>",
  "idempotency_key": "<same as reference_id>",
  "metadata": { "account_ref": "B07", "unit_account_id": "<unit account id>", "entity_id": "<unit account id>", "fund": "estate" }
}
```

- treasury returns the existing intent for a known `reference_id` whatever its status, so every pay
  attempt has its own reference. The client sends one `idempotency_key` per attempt (a double tap
  reuses the intent, a retry after a cancelled prompt starts a new one); with none, the API makes one.

- The gateway is resolved by treasury from the tenant (or property outlet) configuration: Daraja,
  PayHero (`mpesa`, `payhero_momo`, card, bank) or Paystack. `gateway` may pin one when several
  serve the rail. The owner portal reads `GET /pay/{tenant}/gateways` and uses the shared
  `TreasuryPaymentModal`, so the choices match the tenant's real configuration.
- One invoice can also be paid with `reference_type: "invoice"` and the invoice public token.

### Paybill (C2B) account routes (new)

Registered by maskani whenever a unit account is created or its reference changes:

`POST /api/v1/s2s/{tenant}/c2b/account-routes`

```json
{ "account_ref": "B07", "shortcode": "<estate paybill>", "source_service": "maskani",
  "reference_type": "account_payment", "reference_id": "<unit_account_id>", "fund": "estate" }
```

On a Daraja confirmation treasury normalises `BillRefNumber` with `payments.AccountMatchKey` (upper
case, spaces and dashes removed, leading zeros dropped, so `b 07`, `B-07` and `B7` are one key),
matches a route only on the route tenant's own shortcodes, books a succeeded `account_payment` intent
(`reference_id = "C2B-" + TransID`, provider `mpesa_c2b`) and marks the inbox row claimed. A key that
matches two tenants on one paybill, or no route, stays `unreconciled`; maskani's suspense queue reads
it with `GET /api/v1/s2s/{tenant}/c2b/payments?status=unreconciled` and finance assigns it with
`POST /c2b/payments/{trans_id}/claim` (`reference_type`, `reference_id`, `account_ref`).

### Allocation

treasury's invoicing subscriber allocates every `account_payment` intent, paybill or STK alike:
oldest due first across the account's open invoices (`metadata.account_ref`), each through
`SettleInvoiceFromGatewayPayment` with a sub-intent derived from the payment and invoice ids, so a
redelivery never settles twice. The rest is kept on the intent as `metadata.unapplied_amount`. Applying
that credit to a later invoice is not built yet (treasury backlog).

### Statements and balances

- Statement per account: `GET /api/v1/s2s/{tenant}/accounts/{account_ref}/ledger` returns invoices,
  payments, billed and paid totals, held credit and balance. maskani never recomputes ledger figures.
- `treasury.payment.succeeded` (account resolved from `metadata.unit_account_id`, then `entity_id`)
  refreshes maskani's cached `unit_accounts.balance` and purchase progress and publishes
  `maskani.payment.applied`; the cached figure is display only.

### Vendor bills (wave 2.8)

Treasury has no S2S vendor-bill create route, but it already raises payables from events: the
`ServiceDeliveryBillSubscriber` (`internal/modules/arpa/service_delivery_bill_subscriber.go`, durable
`SubscribeQueueWithRebind` on `inventory.service_delivery.created`) and the PO and goods-receipt bill
subscribers. Maskani follows the same shape:

Built 2026-10-16 (maskani `works/vendor_invoices.go`, treasury `1011017a`):

1. Staff (later the vendor supervisor in the vendor portal) enter the invoice exactly as the vendor
   issued it: number, eTIMS (CU) number, date, period, total with VAT and the VAT. The vendor must
   be linked to its treasury supplier first. One number per vendor (unique index).
2. `GET /vendor-invoices/{id}/check` sets it beside the contract: the fee for the period (a fixed
   monthly fee times the calendar months touched, or a per visit fee times visits done), visits
   done, part done and missed, and the credit for missed visits. The credit is never netted into
   the bill: KRA matches a purchase to the supplier's own eTIMS sale by PIN and total, so a credit
   is honoured by approving only an invoice that already reflects it, or rejecting it for a
   corrected one. (The earlier plan said "amount net of the service credit"; that would break the
   eTIMS match.)
3. Approval is on the central engine (module `vendor_bill`, default one approval by
   `vendors.manage`, never the person who entered it). The final approval publishes
   `maskani.vendor_invoice.approved` in the same transaction as the status change.
4. Treasury's `arpa/maskani_vendor_invoice_subscriber.go` raises the bill as invoiced (VAT on the
   line) and submits it through `handlers.SubmitVendorBill`, the same path as the tenant route, so
   treasury's own bill approval rules and the eTIMS purchase apply. Idempotent per invoice.
5. Cancelling an approved, unpaid invoice publishes `maskani.vendor_invoice.cancelled`; treasury voids
   the bill with `VoidBill` (refused once paid or once KRA may hold the purchase).
6. Paid: the hourly `maskani:vendor-invoice-payments` job reads `GET /s2s/{tenant}/ap/bills/by-source`
   (200 ids a call) for approved invoices, keeps the bill number and status in metadata and marks an
   invoice paid when its bill is. `treasury.payout.completed` is not used: it covers settlement
   payouts, not bill payments.

Vendors are linked to treasury vendors by lookup (`GET /api/v1/s2s/{tenant}/ap/vendors`), never by a
typed id.

### Budgets, ledger and cost centres (wave 2.10)

Budget against actual, income and expenditure and the sinking fund statement read treasury's
existing S2S routes (`BudgetsHandler`, `Ledger` and `CostCenters` `RegisterS2SRoutes`). maskani keeps
no copy of budget or ledger figures.

### Deferred

- Treasury instalment plans wired to sale contracts. maskani owns the schedule and raises one
  invoice per due instalment, which already works; see [backlog.md](backlog.md).

## erp-api

pos-api already calls erp-api with `X-API-Key` and `X-Tenant-ID` (`handlers/staff_purchase.go`
`resolveTenant`). The employee list (`GET /api/v1/hrm/employees`) reads the tenant only from the
JWT today, so wave 2.8 makes it accept the S2S tenant the same way, with a search filter and keyset
paging.

| Use | Call |
|---|---|
| Staff picker for work orders and service checks | `GET /api/v1/hrm/employees?search=` with `X-API-Key` and `X-Tenant-ID` |
| Casual worker payments | Created through erp casual payments (`/casual-payments`); maskani stores the employee ID and payment ID on the work order cost line |

## pos-api (Release 2 short stays)

A unit switched to short stay (`metadata.occupancy_mode = "short_stay"`) becomes a room in pos-api's
hotel module under the property's outlet. Bookings, folios, the public booking widget and the booking
policy stay in pos-api. maskani reads bookings and income for the owner and landlord statements. The
S2S room and booking routes are checked, and added in pos-api if missing, in wave 4.

## notifications-api

`POST /api/v1/{tenant}/notifications/messages`

Used directly only for notices to an audience. Everything else is event driven.

- Active channels are **email and WhatsApp** (no SMS). notifications-api's maskani consumer
  (`cmd/worker/maskani_consumer.go`, durable `notifications-maskani`) sends each mapped event in
  [events.md](events.md) by email when the payload has an address (owners' and buyers' email is
  kept in `unit_accounts.metadata.customer_email`) and by WhatsApp with approved `maskani_*`
  UTILITY templates.
- WhatsApp links are always URL buttons on `https://maskaniapp.codevertexafrica.com/{{1}}` with
  the suffix `<slug>/<path>`, never body text. Deep links: `portal`, `portal/purchase`,
  `portal/walk-ins/{id}`, `security/incidents/{id}`, `works/{id}`, `vendors/{id}` (maskani-ui must
  serve these; see its UX spec).
- Bills are itemised. Optional lines show only when present: quantity x rate for rated charges,
  VAT per taxed charge, subtotal and VAT rows only on a taxed bill, the paybill block only when the
  fund has one. WhatsApp uses one of three templates for that reason.
- Phone sign-in codes go on WhatsApp (`auth_otp`, platform number), so tenant plans never block
  sign-in.
- Quiet hours 21:00 to 07:00 for routine notices; emergency alerts bypass them.

## subscriptions-api

- Product `maskani`, plans `MASKANI_STARTER`, `MASKANI_GROWTH`, `MASKANI_PROFESSIONAL`,
  `MASKANI_ENTERPRISE`, service tag `maskani`.
- Seeded in subscriptions-api 641e99c (`cmd/seed/plans_maskani.go`): 10,000, 20,000, 35,000 and
  quote. Each tier also includes the ERP and treasury subscription at that tier.
- Module codes (service tag `maskani`): `maskani_properties`, `maskani_billing`,
  `maskani_utilities`, `maskani_sales`, `maskani_estate`, `maskani_maintenance`,
  `maskani_providers`, `maskani_gate`, `maskani_staff`, `maskani_communication`,
  `maskani_leasing`, `maskani_commercial`, `maskani_portfolios` (every tier),
  `maskani_marketplace` (Growth up).
- Tier capabilities reuse existing codes: `budgeting`, `approval_workflows`, `asset_management`,
  `bi_reports` (Growth up); `api_access`, `custom_workflows`, `audit_trail`, `priority_support`
  (Professional up).
- Limits: `max_units` (150, 400, 1,000, unlimited), `max_employees` (ERP staff 25, 75, 200),
  `max_users` (staff users 10, 30, 100). Portal users never count as staff.
- Runtime: features arrive in the JWT `sub_features` claim; limit checks call
  `GET /api/v1/tenants/{id}/subscription` (cached). A lapsed subscription keeps data readable and
  blocks new records.

## marketflow-api (customer identity, November 2026)

marketflow-api owns customer identity. maskani links billed parties only (tenants and payers who
are invoiced), and a party keeps just the contact id.

- **Client.** `github.com/Bengo-Hub/shared-service-client/crm` (v0.5.0), configured with
  `MARKETFLOW_SERVICE_URL` (default is the in-cluster marketflow-api service) and `INTERNAL_SERVICE_KEY`.
- **Creating a party.** The contact is upserted within a 2 second budget. A CRM answer of 400 or 422
  is shown to the user. An outage saves the party unlinked.
- **Anonymising.** Anonymising a party clears its link and emits the ids-only event
  `privacy.party_anonymised`. It never deletes the CRM contact, because the same contact can carry
  loyalty points, balances or orders in other services. Nothing consumes the event yet.
- **Enquiries.** Enquiries become CRM leads with the source listing through marketflow's S2S
  `POST /internal/contacts/upsert` (create or get by phone). Not wired in R1.

## maps (R3)

Geocoding and map search use the Codevertex maps service (`@bengo-hub/maps`). Not wired in R1.
