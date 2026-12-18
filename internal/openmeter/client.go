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
)

// CustomerKey is OpenMeter's external customer key. In this codebase it is
// always the Milo BillingAccount's metadata.uid (see DesiredCustomer.Key).
// Accepted by EnsureCustomer, GetCustomer, DeleteCustomer and the
// subscription calls.
//
// Distinct from CustomerID: OpenMeter's customerIdOrKey path parameter
// matches on either its own server-assigned id OR this external key for
// those endpoints, but several others (ListInvoices' Customers filter, and
// the meter query endpoint's filterCustomerId) accept ONLY the internal id
// and 400 if handed this key instead. A single plain `string` parameter
// used for both was a real source of confusion (and one live bug caught
// this session, in an e2e test script) — these named types make the two
// impossible to swap by accident; the compiler rejects it.
type CustomerKey string

// CustomerID is OpenMeter's own internal customer id — a server-assigned
// ULID (e.g. "01M25WVCC7N39X1F6MWTQ8SH1H"), found on om.Customer.Id.
// Required by ListInvoices and meter queries' filterCustomerId — see CustomerKey's doc comment for why this is a
// distinct type rather than another plain string.
type CustomerID string

// Client is the typed interface over the OpenMeter API used by the
// reconcilers and the usage API server. It is the seam they depend on.
//
// OpenMeter only meters usage: billing builds and sends every invoice. The
// customer, subscription and invoice calls left here keep each billing
// account's customer (usage is attributed to it), cancel a subscription made
// before billing took invoicing over if one still runs, and clear what
// OpenMeter needs cleared before a customer can be deleted.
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

	// PrepareInvoicesForCustomerDeletion invoices pending lines and deletes
	// zero-total drafts so the customer can be deleted. Returns an error
	// wrapping ErrInvoicesOutstanding while invoices with a balance are not
	// yet paid, voided, or uncollectible.
	PrepareInvoicesForCustomerDeletion(ctx context.Context, customerID CustomerID) error

	// Features (see feature.go).

	// ArchiveUnreferencedMeterFeatures archives every active feature bound to
	// meterSlug that no non-deleted plan version references. Used by the
	// MeterDefinition finalizer so the meter can be deleted (OpenMeter rejects
	// deleting a meter with active features).
	ArchiveUnreferencedMeterFeatures(ctx context.Context, meterSlug string) error

	// Subscriptions (see subscription.go).

	// ListSubscriptions returns every subscription of the customer, live or
	// ended. Returns ErrCustomerNotFound when the customer does not exist.
	ListSubscriptions(ctx context.Context, customerKey CustomerKey) ([]om.Subscription, error)
	// CancelSubscriptions ends every live subscription of the customer
	// immediately. A missing customer is treated as success.
	CancelSubscriptions(ctx context.Context, customerKey CustomerKey) error

	// Usage ingestion (see ingest.go).

	// SubmitUsageBatch ingests already-validated CloudEvents into OpenMeter.
	SubmitUsageBatch(ctx context.Context, events []cloudevents.Event) error

	// Usage queries (see usage.go).

	// QueryMeter reads a meter's aggregated usage, optionally windowed,
	// grouped and filtered by customer and group-by values. Returns
	// ErrMeterNotFound when the meter does not exist.
	QueryMeter(ctx context.Context, q MeterQuery) ([]MeterQueryRow, error)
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
