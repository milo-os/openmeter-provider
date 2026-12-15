// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"errors"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// ChargeMetadataKey is on a line that came from a billing Charge, which
// staff added before charges were removed. Nothing makes these lines any
// more; the invoice writer holds one it can't build.
const ChargeMetadataKey = "datum_charge"

// ChargeDiscountMetadataKey is the percentage off a pending line the
// provider added, for the invoice writer.
const ChargeDiscountMetadataKey = "datum_discount_percent"

// NontaxableTaxCode is Stripe's tax code for a line that's never taxed.
const NontaxableTaxCode = "txcd_00000000"

// ChargeLineRef is where a pending line the provider added is.
type ChargeLineRef struct {
	LineID        string
	InvoiceID     string
	InvoiceStatus om.InvoiceStatus
	InvoiceAt     time.Time
}

// Pending reports whether the line's invoice is still to be issued: it's
// the gathering invoice, or a draft OpenMeter is holding.
func (r ChargeLineRef) Pending() bool {
	return r.InvoiceStatus == om.InvoiceStatusGathering || r.InvoiceStatus == om.InvoiceStatusDraft
}

// chargeLineSearchPageSize is how many of the customer's newest invoices a
// line the provider added is looked for on. It's on the gathering invoice or
// a recent one, never an old one.
const chargeLineSearchPageSize = 50

// InvoiceChargeLinesNow invoices the lines now, together on an invoice of
// their own, leaving every other pending line where it is. With
// progressive billing on, the filter also keeps the customer's usage so
// far off it.
func (c *client) InvoiceChargeLinesNow(ctx context.Context, customerID CustomerID, lineIDs ...string) error {
	if len(lineIDs) == 0 {
		return &PermanentError{Err: errors.New("InvoiceChargeLinesNow needs at least one line")}
	}
	ids := append([]string(nil), lineIDs...)
	resp, err := c.api.InvoicePendingLinesActionWithResponse(ctx, om.InvoicePendingLinesActionJSONRequestBody{
		CustomerId: string(customerID),
		Filters:    &om.InvoicePendingLinesActionFiltersInput{LineIds: &ids},
	})
	if err != nil {
		return classify(nil, nil, err)
	}
	return classify(resp.HTTPResponse, resp.Body, nil)
}
