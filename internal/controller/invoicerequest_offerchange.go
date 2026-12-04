// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// The next invoice of an amended contract.
//
// An amendment made once a contract has started waits for the end of the
// billing period (or of the quarterly or annual fee's period the current
// plan bills in advance): the entitlement records when, as
// OfferChangeAtAnnotation, and changes the subscription's plan then. Until
// that moment OpenMeter has nothing of the new Offer, so the customer's
// pending lines are only the current subscription's. At the change:
//
//   - OpenMeter cancels the current subscription at the change and creates
//     one on the new plan from then, with the same billing anchor.
//   - The cancel syncs the old subscription through its end: its pending
//     lines for periods from the change on (the next month of each fee it
//     bills in advance, queued for that day) are removed, and a line whose
//     period runs across the change is cut short there and prorated. Lines
//     for periods before it, such as fees in arrears for the month ending
//     then, stay and are invoiced that day.
//   - The new subscription invoices each fee it bills in advance for its
//     first period at once, and each fee in arrears at the end of its
//     period. A fee's periods are counted from the billing anchor at its own
//     interval, so a quarterly or annual fee's first period runs from the
//     change to its next boundary, prorated. One-time fees are charged
//     again, which is why billing refuses an amendment that has one.
//
// So a fee in both versions is billed once from the change, by the new one.
// Charges added to the account, on OpenMeter's invoice or still held, belong
// to no subscription and are unaffected.

// scheduledOfferChange returns when be's amended contract takes effect, if
// that's still to come: OfferChangeAtAnnotation, for a contract that hasn't
// stopped and doesn't stop by then. A change already due is made within
// seconds, after which OpenMeter has the new Offer's charges itself.
func scheduledOfferChange(be *billingv1alpha1.BillingEntitlement, account *billingv1alpha1.BillingAccount, now time.Time) (time.Time, bool) {
	if be == nil || be.Spec.Contract == nil || contractStopped(be) {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, be.Annotations[OfferChangeAtAnnotation])
	if err != nil || !at.After(now) {
		return time.Time{}, false
	}
	if stop := contractStopDate(be.Spec.Contract, subscriptionBillingAnchor(account).Day()); !stop.IsZero() && !stop.After(at) {
		// The account moves onto the Offer the contract stops to instead.
		return time.Time{}, false
	}
	return at.UTC(), true
}

// offerChangeIsNext reports whether a change at changeAt comes no later
// than the next invoice: no pending line or held charge is invoiced on an
// earlier day. With nothing pending, the change's own fees are next.
func offerChangeIsNext(changeAt time.Time, upcoming []om.InvoiceLine, held []billingv1alpha1.Charge) bool {
	day := invoiceDate(changeAt)
	for _, line := range upcoming {
		if !line.InvoiceAt.IsZero() && invoiceDate(line.InvoiceAt) < day {
			return false
		}
	}
	for _, c := range held {
		if at := c.Status.InvoiceAt; at != nil && invoiceDate(at.Time) < day {
			return false
		}
	}
	return true
}

// invoiceDate is the day an invoice at t is made, comparable as a string.
func invoiceDate(t time.Time) string {
	return t.UTC().Format(time.DateOnly)
}

// previewOfferChange previews the invoice made when be's amended contract
// takes effect, at changeAt: what's left of the current subscription's
// pending lines once it ends there, the amended Offer's charges from then,
// priced as a contract starting then would be (offerCharges), and charges
// added to the account for that invoice. Usage isn't included, as on every
// next-invoice preview; added charges due on another day are counted, not
// shown.
func (r *InvoiceRequestReconciler) previewOfferChange(
	ctx context.Context,
	ir *billingv1alpha1.InvoiceRequest,
	account *billingv1alpha1.BillingAccount,
	be *billingv1alpha1.BillingEntitlement,
	changeAt time.Time,
	upcoming []om.InvoiceLine,
	held []billingv1alpha1.Charge,
) (ctrl.Result, error) {
	var offer billingv1alpha1.Offer
	if err := r.Get(ctx, types.NamespacedName{Name: be.Spec.OfferRef.Name}, &offer); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get offer: %w", err)
		}
		return ctrl.Result{}, r.fail(ctx, ir, billingv1alpha1.InvoiceRequestReasonFailed,
			fmt.Sprintf("Offer %q not found", be.Spec.OfferRef.Name))
	}
	day := invoiceDate(changeAt)
	elsewhere := 0

	// The current subscription's lines up to the change, and the added
	// charges already on OpenMeter's invoice for that day.
	var kept []om.InvoiceLine
	for _, line := range upcoming {
		if line.Subscription == nil {
			if !line.InvoiceAt.IsZero() && invoiceDate(line.InvoiceAt) != day {
				elsewhere++
				continue
			}
			kept = append(kept, line)
			continue
		}
		if !line.Period.From.Before(changeAt) {
			// Removed with the old subscription; the new one bills the period.
			continue
		}
		if line.Period.To.After(changeAt) {
			cut, err := cutLineAt(line, changeAt)
			if err != nil {
				return ctrl.Result{}, r.fail(ctx, ir, billingv1alpha1.InvoiceRequestReasonFailed, err.Error())
			}
			line = cut
		}
		kept = append(kept, line)
	}
	lines, total, err := requestLines(kept)
	if err != nil {
		return ctrl.Result{}, r.fail(ctx, ir, billingv1alpha1.InvoiceRequestReasonFailed, err.Error())
	}

	// The amended Offer's charges from the change, on the subscription's
	// billing anchor, which the change keeps.
	anchor, invoiceDay := be.Spec.Contract.StartsAt.UTC(), 0
	if contractBillsOnInvoiceDay(be.Spec.Contract) {
		anchor = subscriptionBillingAnchor(account)
		invoiceDay = anchor.Day()
	}
	charges, chargesTotal, err := offerCharges(offerFeesFrom(&offer, be.Spec.Contract.StartsAt.UTC(), invoiceDay, changeAt), changeAt, anchor)
	if err != nil {
		return ctrl.Result{}, r.fail(ctx, ir, billingv1alpha1.InvoiceRequestReasonFailed, err.Error())
	}
	for _, c := range charges {
		lines = append(lines, c.line)
	}

	// Charges added to the account and held for that day's invoice.
	var due []billingv1alpha1.Charge
	for _, c := range held {
		if at := c.Status.InvoiceAt; at == nil || invoiceDate(at.Time) != day {
			elsewhere++
			continue
		}
		due = append(due, c)
	}
	heldLines, heldTotal, err := heldChargeLines(due)
	if err != nil {
		return ctrl.Result{}, err
	}
	lines = append(lines, heldLines...)

	if total, err = openmeter.AddDecimals(total, chargesTotal, heldTotal); err != nil {
		return ctrl.Result{}, r.fail(ctx, ir, billingv1alpha1.InvoiceRequestReasonFailed, err.Error())
	}
	currency := account.Spec.CurrencyCode
	if len(kept) > 0 {
		currency = kept[0].Currency
	}
	msg := fmt.Sprintf("Next invoice on %s, when the contract's new fees take effect", changeAt.Format("Jan 2, 2006"))
	if elsewhere > 0 {
		msg += fmt.Sprintf(". %s due on another day %s on a different invoice and not shown",
			countOf(elsewhere, "added charge", "added charges"), isAre(elsewhere))
	}
	return ctrl.Result{}, r.succeed(ctx, ir, currency, lines, total, msg)
}

// cutLineAt is a pending line of a subscription ending at end, whose period
// runs past it: its period up to end, its amount prorated to match, as
// OpenMeter shortens it when the subscription is canceled.
func cutLineAt(line om.InvoiceLine, end time.Time) (om.InvoiceLine, error) {
	amount, err := openmeter.AmountBeforeTax(line.Totals)
	if err != nil {
		return line, fmt.Errorf("line %s: %w", line.Id, err)
	}
	if amount, err = openmeter.ProrateAmount(amount, end.Sub(line.Period.From), line.Period.To.Sub(line.Period.From)); err != nil {
		return line, fmt.Errorf("line %s: %w", line.Id, err)
	}
	line.Period.To = end
	line.Totals = om.InvoiceTotals{Total: amount, TaxesExclusiveTotal: "0"}
	return line, nil
}

// offerFeesFrom is offer without the fees whose last period ends by from:
// a contract's every fee is on each amendment's plan, and the entitlement
// controller removes one that's over as soon as the plan changes (see
// feeEnds and EventReasonFeeEndedBeforeAmendment), while the invoice it
// would be on is still a draft OpenMeter updates. startsAt and invoiceDay
// count the fees' periods, as for feeEnds.
func offerFeesFrom(offer *billingv1alpha1.Offer, startsAt time.Time, invoiceDay int, from time.Time) *billingv1alpha1.Offer {
	ends, _ := feeEnds(offer, startsAt, invoiceDay)
	over := map[string]bool{}
	for _, end := range ends {
		if !end.EndsAt.After(from) {
			over[end.ItemKey] = true
		}
	}
	if len(over) == 0 {
		return offer
	}
	out := offer.DeepCopy()
	out.Spec.ServicePricings = out.Spec.ServicePricings[:0]
	for _, sp := range offer.Spec.ServicePricings {
		if !over[flatFeeKey(sp)] {
			out.Spec.ServicePricings = append(out.Spec.ServicePricings, sp)
		}
	}
	return out
}

// anchoredPeriod is the period of a fee charged every interval, on a
// subscription anchored at anchor, that t falls in: from <= t < to. Both
// ends are a whole number of intervals from the anchor, on the anchor's day
// of the month or the month's last day when it's shorter (feeEndsAt), as
// OpenMeter counts a rate card's periods from the subscription's billing
// anchor. Each is stepped from the anchor itself, never from the other end:
// a contract anchored on 31 January has a quarter of 31 January to 30
// April, where three months back from 30 April would be 30 January.
func anchoredPeriod(anchor, t time.Time, interval billingv1alpha1.ChargeInterval) (from, to time.Time) {
	anchor, t = anchor.UTC(), t.UTC()
	step := intervalMonths(interval)
	months := (t.Year()-anchor.Year())*12 + int(t.Month()-anchor.Month())
	// A whole number of intervals near t, rounded down; the loops settle it.
	n := months / step
	if months < 0 && months%step != 0 {
		n--
	}
	at := func(n int) time.Time { return feeEndsAt(anchor, interval, int32(n)) }
	for at(n).After(t) {
		n--
	}
	for !at(n + 1).After(t) {
		n++
	}
	return at(n), at(n + 1)
}
