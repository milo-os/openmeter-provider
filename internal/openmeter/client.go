// SPDX-License-Identifier: AGPL-3.0-only

// Package openmeter is a typed client for the OpenMeter metering backend.
// It wraps the generated OpenMeter Go SDK (github.com/openmeterio/openmeter/api/client/go)
// with the Milo-friendly shapes used by the reconcilers: Ensure/Get/Delete
// per resource type, plus permanent-vs-transient error classification.
// Mirrors the amberflo-provider client's architecture.
//
// Each resource type owns its own file (meter.go, customer.go, ...): its
// DesiredX struct, wire-shape translation, and the *client methods that
// implement its slice of the Client interface below. This file holds only
// what every resource type shares — the interface itself, the concrete
// client, and its constructor — so adding a new resource type never
// requires touching an existing one's file, only adding its own and
// extending the interface here.
package openmeter

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	om "github.com/openmeterio/openmeter/api/client/go"
	omv3 "github.com/openmeterio/openmeter/api/v3"
)

// CustomerKey is OpenMeter's external customer key. In this codebase it is
// always the Milo BillingAccount's metadata.uid (see DesiredCustomer.Key).
// Accepted by EnsureCustomer, GetCustomer, DeleteCustomer, and
// EnsureCustomerStripeAppData.
//
// Distinct from CustomerID: OpenMeter's customerIdOrKey path parameter
// matches on either its own server-assigned id OR this external key for
// those endpoints, but several others (UpsertBillingProfileCustomerOverride,
// DeleteBillingProfileCustomerOverride, ListInvoices' Customers filter, and
// the meter query endpoint's filterCustomerId) accept ONLY the internal id
// and 400 if handed this key instead. A single plain `string` parameter
// used for both was a real source of confusion (and one live bug caught
// this session, in an e2e test script) — these named types make the two
// impossible to swap by accident; the compiler rejects it.
type CustomerKey string

// CustomerID is OpenMeter's own internal customer id — a server-assigned
// ULID (e.g. "01M25WVCC7N39X1F6MWTQ8SH1H"), found on om.Customer.Id.
// Required by UpsertBillingProfileCustomerOverride,
// DeleteBillingProfileCustomerOverride, ListInvoices, and meter queries'
// filterCustomerId — see CustomerKey's doc comment for why this is a
// distinct type rather than another plain string.
type CustomerID string

// StripeCustomerID is Stripe's own customer id (e.g. "cus_..."), a third,
// unrelated identifier domain that happens to share a bare "customer id"
// name with CustomerID above. Kept as its own type so the two are never
// confused at a call site (see stripe.go's EnsureCustomerStripeAppData).
type StripeCustomerID string

// Client is the typed interface over the OpenMeter API used by the
// reconcilers. It is the seam the controllers depend on.
type Client interface {
	// Meters (see meter.go).

	// EnsureMeter creates the meter if absent, or updates it in place to
	// match desired's mutable fields (name, description, groupBy); changed
	// reports whether either write happened. Returns a PermanentError if an
	// existing meter's immutable fields (eventType/aggregation/
	// valueProperty) disagree with desired.
	EnsureMeter(ctx context.Context, desired DesiredMeter) (meter om.Meter, changed bool, err error)
	// GetMeter fetches a meter by slug. Returns ErrMeterNotFound when absent.
	GetMeter(ctx context.Context, slug string) (om.Meter, error)
	// DeleteMeter removes a meter by slug. OpenMeter's own not-found answer
	// is treated as success; a 404 from anything else is a PermanentError.
	DeleteMeter(ctx context.Context, slug string) error

	// Customers (see customer.go).

	// EnsureCustomer creates the customer if absent, or updates it in place
	// to match desired's fields.
	EnsureCustomer(ctx context.Context, desired DesiredCustomer) (om.Customer, error)
	// GetCustomer fetches a customer by key. Returns ErrCustomerNotFound
	// when absent.
	GetCustomer(ctx context.Context, key CustomerKey) (om.Customer, error)
	// DeleteCustomer removes a customer by key. NotFound is treated as
	// success.
	DeleteCustomer(ctx context.Context, key CustomerKey) error
	// ReleaseCustomerSubjects clears the customer's usage attribution
	// (subject keys), leaving every other field unchanged. A missing
	// customer or one with no subject keys is a no-op. OpenMeter refuses
	// while a subscription is active, so cancel subscriptions first.
	ReleaseCustomerSubjects(ctx context.Context, key CustomerKey) error

	// Invoices (see invoice.go).

	// ListInvoices returns every invoice for the customer identified by
	// customerID. An empty slice with a nil error means no invoices exist
	// yet. customerID must be OpenMeter's internal customer id (a ULID),
	// not the external key — same caveat as
	// UpsertBillingProfileCustomerOverride.
	ListInvoices(ctx context.Context, customerID CustomerID) ([]om.Invoice, error)
	// PrepareInvoicesForCustomerDeletion invoices pending lines and deletes
	// zero-total drafts so the customer can be deleted. Returns an error
	// wrapping ErrInvoicesOutstanding while invoices with a balance are not
	// yet paid, voided, or uncollectible.
	PrepareInvoicesForCustomerDeletion(ctx context.Context, customerID CustomerID) error

	// Custom Invoicing, for the invoice writer (see custominvoicing.go).
	EnsureCustomInvoicingApp(ctx context.Context, name string) (string, error)
	ListInvoicesAwaitingSync(ctx context.Context, customerID CustomerID) ([]om.Invoice, error)
	DraftSynchronized(ctx context.Context, invoiceID, externalID string, lines []LineExternalID) error
	IssuingSynchronized(ctx context.Context, invoiceID, number, paymentID string, sentAt *time.Time) error
	UpdatePaymentStatus(ctx context.Context, invoiceID string, trigger PaymentTrigger) error
	DeleteInvoice(ctx context.Context, invoiceID string) error

	// Fixed charges (see fixedcharges.go): previews of a customer's flat
	// fees, for InvoiceRequests.

	// UpcomingFixedCharges returns the flat-fee lines on the customer's
	// gathering invoice, with OpenMeter's live totals.
	UpcomingFixedCharges(ctx context.Context, customerID CustomerID) ([]om.InvoiceLine, error)
	// DraftInvoice returns the customer's newest draft invoice with its
	// lines, or nil.
	DraftInvoice(ctx context.Context, customerID CustomerID) (*om.Invoice, error)

	// Stripe app data (see stripe.go).

	// EnsureCustomerStripeAppData upserts the customer's Stripe app data
	// (customer id and, when known, default payment method id) so
	// OpenMeter's own billing engine can charge through Stripe. Takes
	// CustomerID rather than CustomerKey: the underlying endpoint accepts
	// either (OpenMeter's customerIdOrKey union), and every caller reaches
	// this after EnsureCustomer has already resolved the internal id — using
	// it consistently here, like UpsertBillingProfileCustomerOverride and
	// ListInvoices, means CustomerKey only appears where it's actually
	// required (the initial GetCustomer/EnsureCustomer lookup and the
	// delete finalizer, which has no id to read without persisting one).
	EnsureCustomerStripeAppData(ctx context.Context, customerID CustomerID, stripeCustomerID StripeCustomerID, stripeDefaultPaymentMethodID string) error
	// GetCustomerStripeAppData reads the customer's stored Stripe app data.
	// Returns ErrStripeAppDataNotFound when there is none, and
	// ErrStripeAppNotConfigured when the customer's billing profile has no
	// Stripe app.
	GetCustomerStripeAppData(ctx context.Context, customerID CustomerID) (om.StripeCustomerAppData, error)
	// DeleteCustomerStripeAppData removes the customer's Stripe app data,
	// so its Stripe customer can be linked to another customer (OpenMeter
	// links each Stripe customer to one live customer only). Nothing
	// stored, no Stripe app, or no such customer is success.
	DeleteCustomerStripeAppData(ctx context.Context, customerKey CustomerKey) error

	// Billing profiles (see billingprofile.go).

	// EnsureBillingProfile adopts the billing profile identified by
	// existingID once its metadata proves it belongs to
	// desired.AccountKey (falling back to a lookup by account key, then to
	// creating one), and converges it to the default profile's settings
	// with desired's overrides. The result reports a refused existingID
	// and app drift for the caller to surface.
	EnsureBillingProfile(ctx context.Context, existingID string, desired DesiredBillingProfile) (EnsureBillingProfileResult, error)
	// GetBillingProfile fetches a billing profile by id. Returns
	// ErrBillingProfileNotFound when absent.
	GetBillingProfile(ctx context.Context, id string) (om.BillingProfile, error)
	// DeleteBillingProfile removes a billing profile by id. NotFound is
	// treated as success.
	DeleteBillingProfile(ctx context.Context, id string) error
	// UpsertBillingProfileCustomerOverride points the customer identified
	// by customerID at billingProfileID. customerID must be OpenMeter's
	// internal customer id (a ULID) — unlike EnsureCustomer/GetCustomer/
	// EnsureCustomerStripeAppData, this endpoint does not accept the
	// external key (see billingprofile.go for why).
	UpsertBillingProfileCustomerOverride(ctx context.Context, customerID CustomerID, billingProfileID string) error
	// DeleteBillingProfileCustomerOverride removes the customer's
	// override, reverting it to the org default. NotFound is treated as
	// success. customerID must be OpenMeter's internal customer id (a
	// ULID), same caveat as UpsertBillingProfileCustomerOverride.
	DeleteBillingProfileCustomerOverride(ctx context.Context, customerID CustomerID) error

	// Features (see feature.go).

	// EnsureFeature creates the feature if absent. An existing active feature
	// under the same key must already match desired (meter and group-by
	// filters); features are immutable in OpenMeter, so a mismatch is a
	// PermanentError rather than a silent reuse of the wrong definition.
	EnsureFeature(ctx context.Context, desired DesiredFeature) (om.Feature, error)
	// ListFeatures returns every active (non-archived) feature, optionally
	// filtered to the features bound to a single meter.
	ListFeatures(ctx context.Context, meterSlug *string) ([]om.Feature, error)
	// DeleteFeature archives the feature identified by id or key. OpenMeter
	// has no hard feature delete in this API generation — DELETE sets
	// archivedAt. NotFound is treated as success.
	DeleteFeature(ctx context.Context, idOrKey string) error
	// ArchiveFeaturesIfUnreferenced archives each feature in candidateIDs
	// that no non-deleted plan version references. Features still referenced
	// by a plan (including archived versions that may carry subscriptions)
	// are left active.
	ArchiveFeaturesIfUnreferenced(ctx context.Context, candidateIDs []string) error
	// ArchiveUnreferencedMeterFeatures archives every active feature bound to
	// meterSlug that no non-deleted plan version references. Used by the
	// MeterDefinition finalizer so the meter can be deleted (OpenMeter rejects
	// deleting a meter with active features).
	ArchiveUnreferencedMeterFeatures(ctx context.Context, meterSlug string) error

	// Tax codes (see taxcode.go).

	// EnsureTaxCode returns the id of the OpenMeter tax code that maps to
	// stripeCode in the Stripe app, creating it if there's none.
	EnsureTaxCode(ctx context.Context, stripeCode string) (string, error)

	// Plans (see plan.go). They go through OpenMeter's v3 API, the only one
	// that can carry unit conversions.

	// EnsurePlan converges the plan identified by desired.Key to a published
	// (active) version whose content matches desired. A matching active
	// version is a no-op; a pending draft is updated and published; any
	// other difference creates and publishes a new version, which makes
	// OpenMeter archive the previous active one.
	EnsurePlan(ctx context.Context, desired DesiredPlan) (omv3.BillingPlan, error)
	// ListPlanVersions returns every non-deleted version of the plan
	// identified by key, ordered by ascending version. An empty slice means
	// no version exists.
	ListPlanVersions(ctx context.Context, key string) ([]omv3.BillingPlan, error)
	// DeletePlan deletes a single plan version, archiving it first when it
	// is active (OpenMeter refuses to delete an active plan). Already-deleted
	// versions and NotFound are treated as success.
	DeletePlan(ctx context.Context, plan omv3.BillingPlan) error
	// PlanUsageRateCards returns the usage-based rate cards of the plan
	// version with the given id, deleted or not, ready to price usage.
	PlanUsageRateCards(ctx context.Context, planID string) ([]UsageRateCard, error)

	// Subscriptions (see subscription.go).

	// EnsureSubscription converges the customer to exactly one live
	// subscription on the active version of desired.PlanKey: it creates one,
	// changes another plan's subscription to it, or migrates an older
	// version, both immediately (through the v3 API when the plan converts
	// usage, dropping the subscription's metadata). Returns ErrCustomerNotFound,
	// ErrPlanNotPublished, or ErrCustomerBillingNotReady when it cannot.
	EnsureSubscription(ctx context.Context, desired DesiredSubscription) (SubscriptionState, error)
	// ListSubscriptions returns every subscription of the customer, live or
	// ended. Returns ErrCustomerNotFound when the customer does not exist.
	ListSubscriptions(ctx context.Context, customerKey CustomerKey) ([]om.Subscription, error)
	// CancelSubscriptions ends every live subscription of the customer
	// immediately. A missing customer is treated as success.
	CancelSubscriptions(ctx context.Context, customerKey CustomerKey) error
	// EndFees stops charging fees that run for a set number of periods:
	// in the billing period that ends at a fee's EndsAt it removes the fee's
	// item at the next billing cycle, and one found still charging after
	// EndsAt it removes now. See fee_end.go.
	EndFees(ctx context.Context, subscriptionID string, fees []FeeEnd, now time.Time) (FeeEndResult, error)
	// ScheduleContractStop cancels the customer's subscription at a
	// contract's stop, during the billing period that ends there. See
	// contract_stop.go.
	ScheduleContractStop(ctx context.Context, customerKey CustomerKey, stop time.Time) (ContractStopSchedule, error)

	// Usage ingestion (see ingest.go).

	// SubmitUsageBatch ingests already-validated CloudEvents into OpenMeter.
	SubmitUsageBatch(ctx context.Context, events []cloudevents.Event) error

	// Usage queries (see usage.go).

	// QueryMeter reads a meter's aggregated usage, optionally windowed,
	// grouped and filtered by customer and group-by values. Returns
	// ErrMeterNotFound when the meter does not exist.
	QueryMeter(ctx context.Context, q MeterQuery) ([]MeterQueryRow, error)

	// Billing-account cleanup and invoice projection lookups (see
	// billingprofile.go and invoice.go).

	// FindBillingProfilesByAccountKey returns every live, non-default
	// billing profile whose metadata tags it as accountKey's, oldest first.
	FindBillingProfilesByAccountKey(ctx context.Context, accountKey CustomerKey) ([]om.BillingProfile, error)
	// CustomerIDsByKey returns the internal id of every customer, live or
	// soft-deleted, whose external key is exactly key.
	CustomerIDsByKey(ctx context.Context, key CustomerKey) ([]CustomerID, error)
	// ListInvoicesIncludingDeleted is ListInvoices plus the customer's
	// deleted invoices, so a caller can tell "deleted" from "gone", each
	// with its lines.
	ListInvoicesIncludingDeleted(ctx context.Context, customerID CustomerID) ([]om.Invoice, error)

	// Charges staff add (see charges.go).

	// CreateChargeLine adds a billing Charge to the customer's gathering
	// invoice as a pending line.
	CreateChargeLine(ctx context.Context, customerID CustomerID, line ChargeLine) (ChargeLineRef, error)
	// FindChargeLine finds the line for the charge with chargeUID on the
	// customer's gathering invoice or a recent one, or returns nil.
	FindChargeLine(ctx context.Context, customerID CustomerID, chargeUID string) (*ChargeLineRef, error)
	// InvoiceChargeLinesNow invoices pending lines now, together on an
	// invoice of their own.
	InvoiceChargeLinesNow(ctx context.Context, customerID CustomerID, lineIDs ...string) error
	// CurrentBillingPeriodEnd is when the customer's live subscription's
	// current billing period ends; ok is false without one.
	CurrentBillingPeriodEnd(ctx context.Context, customerKey CustomerKey) (end time.Time, ok bool, err error)

	// Contract catch-up lines (see catchup.go).

	// SubscriptionFeeLines returns the subscription's flat-fee lines on the
	// customer's gathering invoice or a recent one.
	SubscriptionFeeLines(ctx context.Context, customerID CustomerID, subscriptionID string) ([]FeeLineRef, error)
	// OtherFeeLines returns the flat-fee lines other subscriptions of the
	// customer hold for time between from and to.
	OtherFeeLines(ctx context.Context, customerID CustomerID, subscriptionID string, from, to time.Time) ([]om.InvoiceLine, error)
	// FindCatchUpLine finds the catch-up line with uid, or returns nil.
	FindCatchUpLine(ctx context.Context, customerID CustomerID, uid string) (*ChargeLineRef, error)
	// CreateCatchUpLine adds a catch-up line to the customer's gathering
	// invoice.
	CreateCatchUpLine(ctx context.Context, customerID CustomerID, line CatchUpLine) (ChargeLineRef, error)
}

// client is the concrete implementation of Client. Its methods are spread
// across each resource type's own file.
type client struct {
	api *om.ClientWithResponses
	v3  *v3API
}

// requestTimeout bounds every OpenMeter HTTP call. The generated SDK
// defaults to a bare &http.Client{}, which has NO timeout — and a
// reconcile's own deadline is minutes. With a single worker per
// controller, one hung connection would otherwise stall every reconcile
// for that long, with nothing logged and no error to retry on. Generous
// enough for a slow list-and-page walk, short enough that a wedged
// connection surfaces as a retryable transient failure instead.
const requestTimeout = 30 * time.Second

// NewClient builds an OpenMeter client against the given server URL,
// authenticating with a bearer token when apiSecret is non-empty.
func NewClient(server string, apiSecret string) (Client, error) {
	if strings.TrimSpace(server) == "" {
		return nil, fmt.Errorf("openmeter: empty server URL")
	}

	hc := &http.Client{Timeout: requestTimeout}
	httpClient := om.WithHTTPClient(hc)

	var api *om.ClientWithResponses
	var err error
	if apiSecret != "" {
		api, err = om.NewAuthClientWithResponses(server, apiSecret, httpClient)
	} else {
		api, err = om.NewClientWithResponses(server, httpClient)
	}
	if err != nil {
		return nil, fmt.Errorf("openmeter: new client: %w", err)
	}
	return &client{api: api, v3: newV3API(server, apiSecret, hc)}, nil
}
