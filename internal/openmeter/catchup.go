// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// Contract catch-up lines.
//
// A contract can start before the account moves onto it: staff enter it
// after the day it starts, or the provider was down when it started.
// OpenMeter can't start a subscription in the past, so the contract's
// subscription starts when the account moves, and OpenMeter charges each
// recurring fee's first period from then. The provider charges the days
// before as a catch-up line per fee: a pending line for the time from the
// contract's start to the subscription's, sized so the two together come to
// what the fee's first period would have charged from the contract's start.
// The invoice writer folds it into the fee's own line on the invoice.

// Metadata keys on a catch-up line.
const (
	// CatchUpMetadataKey is the ServicePricing whose fee the line catches
	// up.
	CatchUpMetadataKey = "datum_contract_catch_up"
	// CatchUpUIDMetadataKey identifies the line for the provider, which
	// adopts a line it created before a lost response: the entitlement's
	// UID and the pricing.
	CatchUpUIDMetadataKey = "datum_contract_catch_up_uid"
	// CatchUpAmountMetadataKey is the line's amount before the fee's
	// discount. OpenMeter ignores a percentage discount on a manual line,
	// so the line's own amount is after it (ChargeDiscountMetadataKey has
	// the percentage), and the invoice writer puts it back.
	CatchUpAmountMetadataKey = "datum_amount_before_discount"
)

// CatchUpLine is the pending line that charges a contract fee's days
// before its subscription started.
type CatchUpLine struct {
	// UID is the line's CatchUpUIDMetadataKey.
	UID string
	// Pricing is the fee's ServicePricing.
	Pricing string
	// Currency is the ISO 4217 currency, e.g. USD.
	Currency string
	// Name and Description are the fee's line's, so the invoice and
	// anything that reads the line's pricing from its description treat it
	// as the fee's.
	Name        string
	Description *string
	// AmountBeforeDiscount is what the days are charged before the fee's
	// discount, DiscountPercent ("" for none).
	AmountBeforeDiscount string
	DiscountPercent      int32
	// From and To are the days charged: the contract's start to the
	// subscription's, half-open.
	From, To time.Time
	// InvoiceAt is when OpenMeter invoices the line: with the fee's first
	// period.
	InvoiceAt time.Time
	// TaxConfig is the fee's.
	TaxConfig *om.TaxConfig
}

// FeeLineRef is one of a subscription's flat-fee lines, with the invoice
// it's on.
type FeeLineRef struct {
	Line          om.InvoiceLine
	InvoiceID     string
	InvoiceStatus om.InvoiceStatus
}

// Pending reports whether the line's invoice is still gathering lines:
// a line added to the customer now joins it.
func (r FeeLineRef) Pending() bool {
	return r.InvoiceStatus == om.InvoiceStatusGathering
}

// SubscriptionFeeLines returns the flat-fee lines OpenMeter holds for
// the subscription, on the customer's gathering invoice or a recent one.
func (c *client) SubscriptionFeeLines(ctx context.Context, customerID CustomerID, subscriptionID string) ([]FeeLineRef, error) {
	invoices, err := c.recentInvoicesWithLines(ctx, customerID)
	if err != nil {
		return nil, err
	}
	var out []FeeLineRef
	for _, inv := range invoices {
		for _, line := range LineItems(inv) {
			if !lineOnSubscription(line, subscriptionID) || !isFlatFee(line) {
				continue
			}
			out = append(out, FeeLineRef{Line: line, InvoiceID: inv.Id, InvoiceStatus: inv.Status})
		}
	}
	return out, nil
}

// OtherFeeLines returns the flat-fee lines with something to charge that
// the customer's other subscriptions (not subscriptionID) hold for time
// between from and to, on the gathering invoice or a recent one: fees the
// customer was already charged for those days.
func (c *client) OtherFeeLines(ctx context.Context, customerID CustomerID, subscriptionID string, from, to time.Time) ([]om.InvoiceLine, error) {
	invoices, err := c.recentInvoicesWithLines(ctx, customerID)
	if err != nil {
		return nil, err
	}
	var out []om.InvoiceLine
	for _, inv := range invoices {
		for _, line := range LineItems(inv) {
			if line.Subscription == nil || lineOnSubscription(line, subscriptionID) || !isFlatFee(line) ||
				!line.Period.From.Before(to) || !line.Period.To.After(from) {
				continue
			}
			if amount, err := FlatFeeLineAmount(line); err != nil || mustBeZero(amount) {
				continue
			}
			out = append(out, line)
		}
	}
	return out, nil
}

// mustBeZero reports whether amount is zero, or isn't a number.
func mustBeZero(amount string) bool {
	zero, err := IsZeroDecimal(amount)
	return err != nil || zero
}

// lineOnSubscription reports whether line is one of subscriptionID's.
// OpenMeter (v1.0.0-beta.236) labels the ids in a line's subscription
// reference wrongly: the subscription's own id comes back as the item's,
// verified against a live instance. Any of the three matching will do, as
// ids are unique.
func lineOnSubscription(line om.InvoiceLine, subscriptionID string) bool {
	ref := line.Subscription
	return ref != nil && subscriptionID != "" &&
		(ref.Subscription.Id == subscriptionID || ref.Item.Id == subscriptionID || ref.Phase.Id == subscriptionID)
}

// FindCatchUpLine finds the catch-up line with uid on the customer's
// gathering invoice or a recent one, or returns nil.
func (c *client) FindCatchUpLine(ctx context.Context, customerID CustomerID, uid string) (*ChargeLineRef, error) {
	invoices, err := c.recentInvoicesWithLines(ctx, customerID)
	if err != nil {
		return nil, err
	}
	for _, inv := range invoices {
		for _, line := range LineItems(inv) {
			if line.Metadata != nil && (*line.Metadata)[CatchUpUIDMetadataKey] == uid {
				return &ChargeLineRef{LineID: line.Id, InvoiceID: inv.Id, InvoiceStatus: inv.Status, InvoiceAt: line.InvoiceAt}, nil
			}
		}
	}
	return nil, nil
}

// CreateCatchUpLine adds line to the customer's gathering invoice.
func (c *client) CreateCatchUpLine(ctx context.Context, customerID CustomerID, line CatchUpLine) (ChargeLineRef, error) {
	if customerID == "" {
		return ChargeLineRef{}, &PermanentError{Err: errors.New("customerID is required")}
	}
	amount, err := DiscountedAmount(line.AmountBeforeDiscount, line.DiscountPercent)
	if err != nil {
		return ChargeLineRef{}, &PermanentError{Err: fmt.Errorf("catch-up amount: %w", err)}
	}
	var price om.RateCardUsageBasedPrice
	if err := price.FromFlatPriceWithPaymentTerm(om.FlatPriceWithPaymentTerm{
		Type:        om.FlatPriceWithPaymentTermTypeFlat,
		Amount:      amount,
		PaymentTerm: ptr(om.PricePaymentTermInAdvance),
	}); err != nil {
		return ChargeLineRef{}, &PermanentError{Err: fmt.Errorf("build flat price: %w", err)}
	}
	metadata := om.Metadata{
		CatchUpMetadataKey:       line.Pricing,
		CatchUpUIDMetadataKey:    line.UID,
		CatchUpAmountMetadataKey: line.AmountBeforeDiscount,
	}
	if line.DiscountPercent > 0 {
		metadata[ChargeDiscountMetadataKey] = fmt.Sprint(line.DiscountPercent)
	}
	resp, err := c.api.CreatePendingInvoiceLineWithResponse(ctx, string(customerID), om.InvoicePendingLineCreateInput{
		Currency: line.Currency,
		Lines: []om.InvoicePendingLineCreate{{
			Name:        line.Name,
			Description: line.Description,
			InvoiceAt:   line.InvoiceAt,
			Period:      om.Period{From: line.From, To: line.To},
			RateCard:    &om.InvoiceUsageBasedRateCard{Price: &price, TaxConfig: line.TaxConfig},
			Metadata:    &metadata,
		}},
	})
	if err != nil {
		return ChargeLineRef{}, classify(nil, nil, err)
	}
	if err := classify(resp.HTTPResponse, resp.Body, nil); err != nil {
		return ChargeLineRef{}, err
	}
	created := resp.JSON201
	if created == nil || len(created.Lines) != 1 {
		return ChargeLineRef{}, &PermanentError{Err: errors.New("create pending line: unexpected response")}
	}
	return ChargeLineRef{
		LineID:        created.Lines[0].Id,
		InvoiceID:     created.Invoice.Id,
		InvoiceStatus: created.Invoice.Status,
		InvoiceAt:     created.Lines[0].InvoiceAt,
	}, nil
}

// recentInvoicesWithLines lists the customer's newest invoices and its
// gathering invoices, however old, with their lines.
func (c *client) recentInvoicesWithLines(ctx context.Context, customerID CustomerID) ([]om.Invoice, error) {
	recent, err := c.newestInvoicesWithLines(ctx, customerID)
	if err != nil {
		return nil, err
	}
	gathering, err := c.listInvoicesWithLines(ctx, customerID, om.InvoiceStatusGathering)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(recent))
	for _, inv := range recent {
		seen[inv.Id] = true
	}
	for _, inv := range gathering {
		if !seen[inv.Id] && !IsInvoiceDeleted(inv) {
			recent = append(recent, inv)
		}
	}
	return recent, nil
}

// newestInvoicesWithLines lists the customer's newest invoices, a page of
// chargeLineSearchPageSize, with their lines.
func (c *client) newestInvoicesWithLines(ctx context.Context, customerID CustomerID) ([]om.Invoice, error) {
	if customerID == "" {
		return nil, &PermanentError{Err: errors.New("customerID is required")}
	}
	pageSize := om.PaginationPageSize(chargeLineSearchPageSize)
	resp, err := c.api.ListInvoicesWithResponse(ctx, &om.ListInvoicesParams{
		Customers: &om.InvoiceListParamsCustomers{string(customerID)},
		Expand:    &om.InvoiceListParamsExpand{om.InvoiceExpandLines},
		PageSize:  &pageSize,
		Order:     ptr(om.SortOrderDESC),
		OrderBy:   ptr(om.InvoiceOrderByCreatedAt),
	})
	if err != nil {
		return nil, classify(nil, nil, err)
	}
	if err := classify(resp.HTTPResponse, resp.Body, nil); err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, &PermanentError{Err: fmt.Errorf("list invoices for %q: empty response body", customerID)}
	}
	var out []om.Invoice
	for _, inv := range resp.JSON200.Items {
		if invoiceBelongsToCustomer(inv, customerID) && !IsInvoiceDeleted(inv) {
			out = append(out, inv)
		}
	}
	return out, nil
}

// FlatFeeLineAmount is what a flat-fee line charges before discounts: its
// flat price, which OpenMeter has already prorated for a part period.
func FlatFeeLineAmount(line om.InvoiceLine) (string, error) {
	price := line.Price
	if line.RateCard != nil && line.RateCard.Price != nil {
		price = line.RateCard.Price
	}
	if price == nil {
		return "", fmt.Errorf("line %s has no price", line.Id)
	}
	flat, err := price.AsFlatPriceWithPaymentTerm()
	if err != nil {
		return "", fmt.Errorf("line %s: %w", line.Id, err)
	}
	return flat.Amount, nil
}

// FirstPeriodCharge is what a recurring fee of amount, charged every
// months months on billing dates counted from anchor, charges from
// startsAt to the billing date end: each period it covers, prorated by
// time for the part it covers, as OpenMeter prorates, and rounded to the
// cent once.
func FirstPeriodCharge(amount string, anchor time.Time, months int, startsAt, end time.Time) (string, error) {
	fee, _, err := parseDecimal(amount)
	if err != nil {
		return "", err
	}
	if months < 1 {
		return "", fmt.Errorf("a fee's period must be at least a month, not %d", months)
	}
	to := end.UTC()
	if !addMonthsClamped(anchor, monthsFrom(anchor, to)).Equal(to) {
		return "", fmt.Errorf("%s isn't a billing date counted from %s", to.Format(time.RFC3339), anchor.UTC().Format(time.RFC3339))
	}
	total := new(big.Rat)
	for to.After(startsAt) {
		from := addMonthsClamped(anchor, monthsFrom(anchor, to)-months)
		if !from.Before(to) {
			return "", fmt.Errorf("%s isn't a billing date counted from %s", end.UTC().Format(time.RFC3339), anchor.UTC().Format(time.RFC3339))
		}
		part, whole := to.Sub(latest(from, startsAt)), to.Sub(from)
		total.Add(total, new(big.Rat).Mul(fee, big.NewRat(int64(part), int64(whole))))
		to = from
	}
	return roundCents(total), nil
}

// SubtractAmounts returns a minus b, with as many decimal places as the
// more precise of them.
func SubtractAmounts(a, b string) (string, error) {
	return subtractDecimal(a, b)
}
