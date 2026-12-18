// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"fmt"
	"strings"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	"github.com/shopspring/decimal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// maxStripeInvoiceLines is the most lines a StripeInvoice takes.
const maxStripeInvoiceLines = 250

// invoiceWriterLines builds the StripeInvoice lines for inv from its own:
//
//   - A line from the account's fees or usage becomes one Stripe line
//     per detailed line OpenMeter worked out for it: one for a fee, one per
//     tier of usage. Its pricing is the ServicePricing its rate card's
//     description names (see offer_mapping.go), so the Stripe line is that
//     pricing's Product; its quantity, unit price and amount are
//     OpenMeter's, and its discount is the rate card's percentage.
//   - A line from a charge staff added (it carries datum_charge) can't be
//     built: charges have been removed, and the line doesn't say what it's
//     for. Billing puts lines staff add on the invoices it builds.
//   - A contract fee's catch-up line (datum_contract_catch_up: the days
//     before its subscription started, which the provider no longer adds,
//     see openmeter/catchup.go) is folded into the fee's first-period line
//     when it runs on from it and neither is discounted, so the fee's first
//     period is one line from the contract's start. Otherwise it's a line
//     of its own, under the fee's pricing.
//
// A detailed line with nothing to bill is left off. When a line can't be
// built, held says why: the invoice waits until someone looks.
func invoiceWriterLines(inv om.Invoice, supplyDates map[string]billingv1alpha1.ServicePeriod) (lines []stripev1alpha1.StripeInvoiceLine, held string) {
	if inv.Lines == nil {
		return nil, "OpenMeter returned it without its lines"
	}
	var out, catchUps []stripev1alpha1.StripeInvoiceLine
	for _, line := range *inv.Lines {
		if line.DeletedAt != nil || line.Status != om.InvoiceLineStatusValid {
			continue
		}
		if pricing := lineMetadata(line.Metadata)[openmeter.CatchUpMetadataKey]; pricing != "" {
			l, held := catchUpWriterLine(line, pricing)
			if held != "" {
				return nil, held
			}
			catchUps = append(catchUps, l)
			continue
		}
		if ref := lineMetadata(line.Metadata)[openmeter.ChargeMetadataKey]; ref != "" {
			return nil, fmt.Sprintf("line %s (%s) is for charge %s, and charges have been removed", line.Id, line.Name, ref)
		}
		built, held := usageWriterLines(line, supplyDates)
		if held != "" {
			return nil, held
		}
		out = append(out, built...)
	}
	out = foldCatchUps(out, catchUps)
	if len(out) > maxStripeInvoiceLines {
		return nil, fmt.Sprintf("it has %d lines to bill, more than a StripeInvoice takes (%d)", len(out), maxStripeInvoiceLines)
	}
	return out, ""
}

// catchUpWriterLine builds the Stripe line for a contract fee's catch-up
// line, under pricing, the fee's: its amount before the fee's discount, and
// the discount, from the line's metadata.
func catchUpWriterLine(line om.InvoiceLine, pricing string) (stripev1alpha1.StripeInvoiceLine, string) {
	meta := lineMetadata(line.Metadata)
	amount, err := decimal.NewFromString(meta[openmeter.CatchUpAmountMetadataKey])
	if err != nil || amount.IsNegative() {
		return stripev1alpha1.StripeInvoiceLine{}, fmt.Sprintf("catch-up line %s has amount %q, which can't be billed",
			line.Id, meta[openmeter.CatchUpAmountMetadataKey])
	}
	var rateCardTax *om.TaxConfig
	if line.RateCard != nil {
		rateCardTax = line.RateCard.TaxConfig
	}
	return stripev1alpha1.StripeInvoiceLine{
		Key:               line.Id,
		Description:       truncate(line.Name, 500),
		ServicePricingRef: stripev1alpha1.ServicePricingRef{Namespace: billingv1alpha1.DefaultServicePricingNamespace, Name: pricing},
		Quantity:          "1",
		UnitAmount:        amount.StringFixed(2),
		Amount:            amount.StringFixed(2),
		Period:            inclusivePeriod(line.Period),
		Tax:               lineTax(line.TaxConfig, rateCardTax),
		DiscountPercent:   meta[openmeter.ChargeDiscountMetadataKey],
		Metadata: map[string]string{
			lineMetadataServicePricing: pricing,
			lineMetadataOpenMeterLine:  line.Id,
			lineMetadataCatchUp:        "true",
		},
	}, ""
}

// lineMetadataCatchUp marks a Stripe line as, or as holding, a contract
// fee's catch-up.
const lineMetadataCatchUp = "contract_catch_up"

// foldCatchUps adds each catch-up line to the line of its fee's first
// period on the invoice, when there is one that starts the second after it
// ends, and neither is discounted: the fee's line then runs from the
// catch-up's start, for both amounts, as one unit. Folding a discounted
// line could round the discount a cent differently from OpenMeter, whose
// totals the invoice must match, so it stays a line of its own, as does a
// catch-up whose fee's first period isn't on the invoice.
func foldCatchUps(lines, catchUps []stripev1alpha1.StripeInvoiceLine) []stripev1alpha1.StripeInvoiceLine {
	for _, cu := range catchUps {
		folded := false
		for i := range lines {
			l := &lines[i]
			if l.ServicePricingRef != cu.ServicePricingRef || l.DiscountPercent != "" || cu.DiscountPercent != "" ||
				l.Metadata[lineMetadataCatchUp] != "" || !l.Period.Start.Equal(ptr.To(metav1.NewTime(cu.Period.End.Add(time.Second)))) {
				continue
			}
			a, err1 := decimal.NewFromString(l.Amount)
			b, err2 := decimal.NewFromString(cu.Amount)
			if err1 != nil || err2 != nil {
				continue
			}
			total := a.Add(b).StringFixed(2)
			l.Quantity, l.UnitAmount, l.Amount = "1", total, total
			l.Period.Start = cu.Period.Start
			l.Metadata[lineMetadataCatchUp] = cu.Key
			folded = true
			break
		}
		if !folded {
			lines = append(lines, cu)
		}
	}
	return lines
}

// usageWriterLines builds the Stripe lines for one of the account's fee or
// usage lines: one per detailed line with something to bill.
func usageWriterLines(line om.InvoiceLine, supplyDates map[string]billingv1alpha1.ServicePeriod) ([]stripev1alpha1.StripeInvoiceLine, string) {
	var details []om.InvoiceDetailedLine
	if line.Children != nil {
		for _, d := range *line.Children {
			if d.DeletedAt == nil && !isZero(d.Totals.Amount) {
				details = append(details, d)
			}
		}
	}
	if len(details) == 0 {
		if !isZero(line.Totals.Amount) {
			return nil, fmt.Sprintf("line %s (%s) has an amount but no detailed lines", line.Id, line.Name)
		}
		return nil, ""
	}
	pricing := pricingFromDescription(line.Description)
	if pricing == "" {
		return nil, fmt.Sprintf("line %s (%s) doesn't name the ServicePricing it's for", line.Id, line.Name)
	}
	out := make([]stripev1alpha1.StripeInvoiceLine, 0, len(details))
	for _, d := range details {
		amount, err := decimal.NewFromString(d.Totals.Amount)
		if err != nil || amount.IsNegative() {
			return nil, fmt.Sprintf("detailed line %s has amount %q, which can't be billed", d.Id, d.Totals.Amount)
		}
		quantity, unit := quantityAndUnit(d.Quantity, d.PerUnitAmount, amount)
		l := stripev1alpha1.StripeInvoiceLine{
			Key:               d.Id,
			Description:       truncate(d.Name, 500),
			ServicePricingRef: stripev1alpha1.ServicePricingRef{Namespace: billingv1alpha1.DefaultServicePricingNamespace, Name: pricing},
			Quantity:          quantity,
			UnitAmount:        unit,
			Amount:            amount.String(),
			Period:            inclusivePeriod(d.Period),
			Tax:               lineTax(d.TaxConfig, line.TaxConfig),
			Metadata: map[string]string{
				lineMetadataServicePricing: pricing,
				lineMetadataOpenMeterLine:  line.Id,
			},
		}
		// A one-time fee's supply date, when its service has one, is its
		// line's period, whatever OpenMeter's is.
		if supply, ok := supplyDates[pricing]; ok {
			if period, ok := supplyPeriod(supply); ok {
				l.Period = period
			}
		}
		percent, ok := discountPercent(d, line)
		if !ok {
			return nil, fmt.Sprintf("detailed line %s's discount isn't a single percentage Stripe can take", d.Id)
		}
		l.DiscountPercent = percent
		out = append(out, l)
	}
	return out, ""
}

// feeSupplyDates are the supply dates of the account's one-time services,
// from billing's status.services, by the service's key. The writer looks
// lines up by pricing name, which is the service's key unless the Offer
// gave the line a key of its own.
func feeSupplyDates(account *billingv1alpha1.BillingAccount) map[string]billingv1alpha1.ServicePeriod {
	out := map[string]billingv1alpha1.ServicePeriod{}
	for _, svc := range account.Status.Services {
		if svc.ChargeType == billingv1alpha1.ChargeTypeOneTime && svc.ServicePeriod != nil {
			out[svc.Key] = *svc.ServicePeriod
		}
	}
	return out
}

// supplyPeriod is a supply date as a Stripe line's period: from the start
// of its first day to the last second of its last, in UTC. ok is false for
// dates that don't parse, which billing refuses.
func supplyPeriod(p billingv1alpha1.ServicePeriod) (stripev1alpha1.StripeInvoiceLinePeriod, bool) {
	start, err1 := time.Parse(time.DateOnly, p.Start)
	end, err2 := time.Parse(time.DateOnly, p.End)
	if err1 != nil || err2 != nil || end.Before(start) {
		return stripev1alpha1.StripeInvoiceLinePeriod{}, false
	}
	return stripev1alpha1.StripeInvoiceLinePeriod{
		Start: metav1.NewTime(start),
		End:   metav1.NewTime(end.AddDate(0, 0, 1).Add(-time.Second)),
	}, true
}

// pricingFromDescription is the ServicePricing a rate card's description
// names: offer_mapping.go writes "ServicePricing <name>", then optionally
// its service and unit.
func pricingFromDescription(description *string) string {
	if description == nil {
		return ""
	}
	rest, ok := strings.CutPrefix(*description, "ServicePricing ")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, " ")
	return name
}

const (
	// invoiceQuantityPlaces is how many decimal places a quantity is shown
	// to on an invoice, as AWS shows usage.
	invoiceQuantityPlaces = 3
	// stripeQuantityPlaces is the most decimal places Stripe takes.
	stripeQuantityPlaces = 12
)

// quantityAndUnit is the Stripe line's quantity and unit price. OpenMeter's
// own are used when they multiply out to its amount, to the cent; a fee
// prorated or folded into one price (a fee's quantity is part of its flat
// price) becomes one of its amount.
//
// The quantity is printed on the invoice, and metered usage converted
// between units carries twenty-odd decimal places. Once OpenMeter's own
// quantity comes to the amount, it's rounded to the fewest places, from
// three, that still do and aren't zero. Rounding first would let an
// adjusted amount pass as ordinary usage.
func quantityAndUnit(quantity, perUnit *string, amount decimal.Decimal) (string, string) {
	if quantity != nil && perUnit != nil {
		q, err1 := decimal.NewFromString(*quantity)
		u, err2 := decimal.NewFromString(*perUnit)
		if err1 == nil && err2 == nil && q.IsPositive() && !u.IsNegative() && q.Mul(u).Round(2).Equal(amount) {
			for places := int32(invoiceQuantityPlaces); places <= stripeQuantityPlaces; places++ {
				if r := q.Round(places); r.IsPositive() && r.Mul(u).Round(2).Equal(amount) {
					return r.String(), u.String()
				}
			}
		}
	}
	return "1", amount.String()
}

// discountPercent is the percentage off a detailed line, as a
// StripeInvoiceLine takes it: at most two decimal places, up to 100. ok is
// false for a discount that can't be written that way.
//
// OpenMeter records a rate card's percentage discount on each detailed
// line it applies to, as an amount discount whose reason is
// ratecard_percentage; the rate card snapshot on the line may not carry
// it. A detailed line with no amount discounts falls back to the rate
// cards'. A maximum-spend discount, or two different percentages, can't be
// one Stripe coupon.
func discountPercent(d om.InvoiceDetailedLine, line om.InvoiceLine) (string, bool) {
	var found []decimal.Decimal
	if d.Discounts != nil && d.Discounts.Amount != nil {
		for _, a := range *d.Discounts.Amount {
			if a.DeletedAt != nil {
				continue
			}
			kind, err := a.Reason.Discriminator()
			if err != nil {
				return "", false
			}
			if kind != string(om.DiscountReasonRatecardPercentageTypeRatecardPercentage) {
				if isZero(a.Amount) {
					continue
				}
				return "", false
			}
			reason, err := a.Reason.AsDiscountReasonRatecardPercentage()
			if err != nil {
				return "", false
			}
			p, err := percentValue(reason.Percentage)
			if err != nil {
				return "", false
			}
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		var discounts *om.BillingDiscounts
		switch {
		case d.RateCard != nil && d.RateCard.Discounts != nil:
			discounts = d.RateCard.Discounts
		case line.RateCard != nil && line.RateCard.Discounts != nil:
			discounts = line.RateCard.Discounts
		}
		if discounts != nil && discounts.Percentage != nil {
			p, err := percentValue(discounts.Percentage.Percentage)
			if err != nil {
				return "", false
			}
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		return "", true
	}
	p := found[0]
	for _, other := range found[1:] {
		if !other.Equal(p) {
			return "", false
		}
	}
	if !p.IsPositive() {
		return "", true
	}
	if p.GreaterThan(decimal.NewFromInt(100)) || !p.Round(2).Equal(p) {
		return "", false
	}
	return p.String(), true
}

// percentValue is an OpenMeter percentage as a number: its String() adds
// a "%".
func percentValue(p om.Percentage) (decimal.Decimal, error) {
	return decimal.NewFromString(p.Decimal.String())
}

// lineTax is a Stripe line's tax code: the detailed line's, else its line's.
// Without one, the line is taxed as its Product is.
func lineTax(configs ...*om.TaxConfig) *stripev1alpha1.StripeInvoiceLineTax {
	for _, c := range configs {
		if c != nil && c.Stripe != nil && c.Stripe.Code != "" {
			return &stripev1alpha1.StripeInvoiceLineTax{Code: c.Stripe.Code}
		}
	}
	return nil
}

// inclusivePeriod turns OpenMeter's half-open period into a Stripe line's,
// which includes both ends: the end is the last whole second before
// OpenMeter's, as invoicePeriod does for an Invoice.
func inclusivePeriod(p om.Period) stripev1alpha1.StripeInvoiceLinePeriod {
	start := p.From.Truncate(time.Second)
	end := start
	if last := p.To.Add(-time.Nanosecond).Truncate(time.Second); last.After(start) {
		end = last
	}
	return stripev1alpha1.StripeInvoiceLinePeriod{Start: metav1.NewTime(start.UTC()), End: metav1.NewTime(end.UTC())}
}

func lineMetadata(m *om.Metadata) map[string]string {
	if m == nil {
		return nil
	}
	return *m
}

func isZero(amount string) bool {
	d, err := decimal.NewFromString(amount)
	return err == nil && d.IsZero()
}

// truncate keeps the first n characters of s.
func truncate(s string, n int) string {
	if runes := []rune(s); len(runes) > n {
		return string(runes[:n])
	}
	return s
}
