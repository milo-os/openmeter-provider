// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	"github.com/shopspring/decimal"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// A contract charged from before its subscription started.
//
// Billing lets a contract start up to 31 days before it's set, and a
// contract set on time can still be moved onto late, when the provider was
// down on the day. OpenMeter can't start a subscription in the past, so the
// account moves onto the contract's Offer late, on a subscription that
// starts contractLateStartLead after the move (DesiredSubscription
// LateStartLead), and OpenMeter charges each recurring fee's first period
// from then. The days before are charged here, as a catch-up line per fee:
// from the contract's start to the subscription's, sized so the two come to
// the fee's first period charged from the contract's start. The catch-up is
// due when the fee's first period is, and once the subscription starts the
// provider invoices what's due together, and the invoice writer folds the
// catch-up into the fee's line.
//
// OpenMeter works out the fee's first period when the subscription is made,
// and invoices it when the subscription starts, so the catch-up is added in
// between. When it can't be (OpenMeter was slow, or the account couldn't
// pay and was moved at once), it's invoiced on its own.

const (
	// contractLateStartLead is how long after the account moves onto a
	// contract that started earlier its subscription starts.
	contractLateStartLead = 30 * time.Second
	// contractCatchUpWindow is how recently a subscription must have
	// started, if it has, to be taken as the one that moved the account
	// onto its contract late. An account on a contract since before the
	// provider recorded ContractStartedAnnotation is never charged again.
	contractCatchUpWindow = time.Hour
	// contractCatchUpPoll is how often the provider looks for the first
	// period of the fees billed in advance while OpenMeter works them out:
	// the first invoice waits for them.
	contractCatchUpPoll = 5 * time.Second
	// contractCatchUpArrearsPoll is how often it looks for the first period
	// of a fee billed in arrears once the first invoice is out. OpenMeter
	// lines up charges only as far as the next billing date, so a quarterly
	// or annual fee's first period shows up within its last month, which an
	// hourly look (or the entitlement's half-hourly resync) catches well
	// before it's invoiced, with its catch-up due alongside.
	contractCatchUpArrearsPoll = time.Hour
	// contractCatchUpInvoiced ends ContractCatchUpAnnotation's value once
	// the contract's first charges have been invoiced, while fees billed in
	// arrears are still to be caught up.
	contractCatchUpInvoiced = ";invoiced"
)

// ContractCatchUpFeesAnnotation records on a BillingEntitlement, while
// ContractCatchUpAnnotation is there, the fees (their ServicePricings,
// comma-separated) already caught up, or that won't be. A fee billed in
// arrears can wait months for its first period, and by then the catch-up
// lines of the others may be on invoices too old to find, so a fee is
// recorded as done as soon as its catch-up exists, and never looked at
// again: it can't be charged twice.
const ContractCatchUpFeesAnnotation = "openmeter.miloapis.com/contractCatchUpFees"

// caughtUpFees are the fees ContractCatchUpFeesAnnotation records.
func caughtUpFees(be *billingv1alpha1.BillingEntitlement) map[string]bool {
	done := map[string]bool{}
	for _, name := range strings.Split(be.Annotations[ContractCatchUpFeesAnnotation], ",") {
		if name != "" {
			done[name] = true
		}
	}
	return done
}

// recordCaughtUp adds names to ContractCatchUpFeesAnnotation.
func (r *BillingEntitlementReconciler) recordCaughtUp(ctx context.Context, be *billingv1alpha1.BillingEntitlement, names ...string) error {
	done := caughtUpFees(be)
	all := strings.Split(be.Annotations[ContractCatchUpFeesAnnotation], ",")
	if all[0] == "" {
		all = nil
	}
	for _, name := range names {
		if !done[name] {
			done[name] = true
			all = append(all, name)
		}
	}
	base := be.DeepCopy()
	if be.Annotations == nil {
		be.Annotations = map[string]string{}
	}
	be.Annotations[ContractCatchUpFeesAnnotation] = strings.Join(all, ",")
	if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record the fees caught up: %w", err)
	}
	return nil
}

// recordContractCatchUp records ContractCatchUpAnnotation when current, the
// subscription the account has just moved onto its contract on, started
// after the contract and offer has recurring fees to catch up.
func (r *BillingEntitlementReconciler) recordContractCatchUp(ctx context.Context, be *billingv1alpha1.BillingEntitlement,
	offer *billingv1alpha1.Offer, current om.Subscription, now time.Time) error {
	if _, ok := be.Annotations[ContractCatchUpAnnotation]; ok || current.Id == "" {
		return nil
	}
	late := current.ActiveFrom.Sub(be.Spec.Contract.StartsAt.UTC())
	if late <= openmeter.ContractStartTolerance || now.Sub(current.ActiveFrom) > contractCatchUpWindow {
		return nil
	}
	if len(recurringFees(offer)) == 0 {
		return nil
	}
	base := be.DeepCopy()
	if be.Annotations == nil {
		be.Annotations = map[string]string{}
	}
	be.Annotations[ContractCatchUpAnnotation] = current.Id
	if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record the contract's catch-up: %w", err)
	}
	return nil
}

// chargeContractCatchUp adds the catch-up line of each of offer's recurring
// fees for the account's contract, whose subscription started after it, as
// ContractCatchUpAnnotation's value (record) names it. Once the subscription
// starts and every fee billed in advance is caught up, it invoices the
// contract's first charges together and records that on the annotation.
// It returns how soon to look again while a fee's first period is still to
// come from OpenMeter, and removes the annotation once every fee is caught
// up.
func (r *BillingEntitlementReconciler) chargeContractCatchUp(ctx context.Context, be *billingv1alpha1.BillingEntitlement,
	account *billingv1alpha1.BillingAccount, offer *billingv1alpha1.Offer, record string, now time.Time) (time.Duration, error) {
	subscriptionID, invoiced := strings.CutSuffix(record, contractCatchUpInvoiced)
	customer, err := r.OpenMeterClient.GetCustomer(ctx, openmeter.CustomerKey(account.UID))
	if errors.Is(err, openmeter.ErrCustomerNotFound) {
		return contractCatchUpPoll, nil
	}
	if err != nil {
		return 0, err
	}
	customerID := openmeter.CustomerID(customer.Id)
	lines, err := r.OpenMeterClient.SubscriptionFeeLines(ctx, customerID, subscriptionID)
	if err != nil {
		return 0, err
	}

	contract := be.Spec.Contract
	startsAt := contract.StartsAt.UTC()
	anchor := startsAt
	if day := contractSetBillingDay(contract, subscriptionBillingAnchor(account).Day()); day > 0 {
		anchor = billingAnchorOn(day)
	}

	var charged, separate, unpriced []string
	var catchUps []openmeter.ChargeLineRef
	// waiting is for the first period of a fee billed in advance, which the
	// first invoice needs; waitingArrears for one billed in arrears.
	waiting, waitingArrears := false, false
	// Days the account's previous plan already charged fixed fees for
	// aren't charged again: billing refuses a contract starting before
	// today over an Offer with recurring fees, but not one set on a new
	// entitlement after the old one was deleted.
	// Decided once, before any fee is caught up.
	done := caughtUpFees(be)
	if len(done) == 0 {
		skip, err := r.previousPlanCharged(ctx, be, customerID, subscriptionID, lines, startsAt)
		if err != nil {
			return 0, err
		}
		if skip {
			var names []string
			for _, sp := range recurringFees(offer) {
				names = append(names, sp.Name)
			}
			if err := r.recordCaughtUp(ctx, be, names...); err != nil {
				return 0, err
			}
			done = caughtUpFees(be)
		}
	}
	lineCount := map[string]int{}
	for _, sp := range recurringFees(offer) {
		lineCount[sp.Name]++
	}
	for _, sp := range recurringFees(offer) {
		uid := string(be.UID) + "/" + sp.Name
		if lineCount[sp.Name] > 1 {
			// OpenMeter's lines only name the pricing, so which of its fees
			// each is for can't be told.
			if !done[sp.Name] {
				unpriced = append(unpriced, fmt.Sprintf("%s (the contract charges it more than once)", feeDisplayName(sp)))
				if err := r.recordCaughtUp(ctx, be, sp.Name); err != nil {
					return 0, err
				}
				done[sp.Name] = true
			}
			continue
		}
		if done[sp.Name] {
			// Caught up already. Until the first invoice is out, its line
			// is recent, and invoiced with it.
			if !invoiced {
				existing, err := r.OpenMeterClient.FindCatchUpLine(ctx, customerID, uid)
				if err != nil {
					return 0, err
				}
				if existing != nil {
					catchUps = append(catchUps, *existing)
				}
			}
			continue
		}
		// A line made on a pass that couldn't record it.
		existing, err := r.OpenMeterClient.FindCatchUpLine(ctx, customerID, uid)
		if err != nil {
			return 0, err
		}
		if existing != nil {
			catchUps = append(catchUps, *existing)
			if err := r.recordCaughtUp(ctx, be, sp.Name); err != nil {
				return 0, err
			}
			continue
		}
		first, ok := firstFeeLine(lines, sp.Name)
		if !ok {
			// OpenMeter hasn't worked out the fee's first period yet.
			if feeInArrears(sp) {
				waitingArrears = true
			} else {
				waiting = true
			}
			continue
		}
		line, err := catchUpLine(sp, first, uid, anchor, startsAt, now)
		if err != nil {
			// Nothing to retry: OpenMeter's first period isn't one the
			// provider can price from the contract's start.
			unpriced = append(unpriced, fmt.Sprintf("%s (%v)", feeDisplayName(sp), err))
			if err := r.recordCaughtUp(ctx, be, sp.Name); err != nil {
				return 0, err
			}
			continue
		}
		if line == nil {
			if err := r.recordCaughtUp(ctx, be, sp.Name); err != nil {
				return 0, err
			}
			continue
		}
		ref, err := r.OpenMeterClient.CreateCatchUpLine(ctx, customerID, *line)
		if err != nil {
			return 0, fmt.Errorf("fee %s: %w", sp.Name, err)
		}
		catchUps = append(catchUps, ref)
		if err := r.recordCaughtUp(ctx, be, sp.Name); err != nil {
			return 0, err
		}
		what := fmt.Sprintf("%s %s for %s to %s", feeDisplayName(sp), line.AmountBeforeDiscount,
			line.From.Format(time.RFC3339), line.To.Format(time.RFC3339))
		charged = append(charged, what)
		if !first.Pending() {
			separate = append(separate, what)
		}
	}

	if len(charged) > 0 {
		r.event(be, "Normal", EventReasonContractCatchUpCharged, fmt.Sprintf(
			"the contract started at %s, before its subscription; charged the days before with each fee's first period: %s",
			startsAt.Format(time.RFC3339), strings.Join(charged, "; ")))
	}
	if len(separate) > 0 {
		r.event(be, "Warning", EventReasonContractCatchUpSeparate, fmt.Sprintf(
			"the fees' first period was invoiced before the days before it could join it, so they're invoiced on their own: %s",
			strings.Join(separate, "; ")))
	}
	if len(unpriced) > 0 {
		r.event(be, "Warning", EventReasonContractCatchUpSeparate, fmt.Sprintf(
			"the days from the contract's start, %s, to its subscription's aren't charged for these fees, which need a charge for them: %s",
			startsAt.Format(time.RFC3339), strings.Join(unpriced, "; ")))
	}
	if waiting && !invoiced {
		return contractCatchUpPoll, nil
	}

	// Once the subscription starts, what's due then is invoiced together
	// now: the one-time fees, the first period of each fee billed in
	// advance, and their catch-ups. OpenMeter would collect them within
	// minutes; this is at once, and keeps them on one invoice. A catch-up
	// for a fee billed in arrears is due, and invoiced, with its fee, so the
	// first invoice doesn't wait for it.
	if !invoiced {
		if start := subscriptionStart(lines); now.Before(start) {
			return untilJustAfter(start, now), nil
		}
		if err := r.invoiceFirstCharges(ctx, customerID, lines, catchUps, now); err != nil {
			return 0, err
		}
	}
	if waiting || waitingArrears {
		if !invoiced {
			base := be.DeepCopy()
			be.Annotations[ContractCatchUpAnnotation] = subscriptionID + contractCatchUpInvoiced
			if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
				return 0, fmt.Errorf("record the contract's first charges as invoiced: %w", err)
			}
		}
		return contractCatchUpArrearsPoll, nil
	}
	base := be.DeepCopy()
	delete(be.Annotations, ContractCatchUpAnnotation)
	delete(be.Annotations, ContractCatchUpFeesAnnotation)
	if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
		return 0, fmt.Errorf("record the contract's catch-up as done: %w", err)
	}
	return 0, nil
}

// invoiceFirstCharges invoices, together, the subscription's lines and the
// catch-ups that are due now.
func (r *BillingEntitlementReconciler) invoiceFirstCharges(ctx context.Context, customerID openmeter.CustomerID,
	lines []openmeter.FeeLineRef, catchUps []openmeter.ChargeLineRef, now time.Time) error {
	var due []string
	for _, ref := range lines {
		if ref.Pending() && !ref.Line.InvoiceAt.After(now) {
			due = append(due, ref.Line.Id)
		}
	}
	for _, ref := range catchUps {
		if ref.Pending() && !ref.InvoiceAt.After(now) {
			due = append(due, ref.LineID)
		}
	}
	if len(due) == 0 {
		return nil
	}
	if err := r.OpenMeterClient.InvoiceChargeLinesNow(ctx, customerID, due...); err != nil {
		return fmt.Errorf("invoice the contract's first charges: %w", err)
	}
	return nil
}

// previousPlanCharged reports whether the account's other subscriptions
// charged fixed fees for the days from the contract's start to its
// subscription's, so they mustn't be caught up, and says so in an event.
// Catch-up lines are the provider's own, on no subscription, so the answer
// doesn't change once they're added.
func (r *BillingEntitlementReconciler) previousPlanCharged(ctx context.Context, be *billingv1alpha1.BillingEntitlement,
	customerID openmeter.CustomerID, subscriptionID string, lines []openmeter.FeeLineRef, startsAt time.Time) (bool, error) {
	start := subscriptionStart(lines)
	if start.IsZero() || !start.After(startsAt) {
		return false, nil
	}
	other, err := r.OpenMeterClient.OtherFeeLines(ctx, customerID, subscriptionID, startsAt, start)
	if err != nil || len(other) == 0 {
		return false, err
	}
	names := make([]string, 0, len(other))
	for _, l := range other {
		names = append(names, fmt.Sprintf("%s for %s to %s", l.Name, l.Period.From.UTC().Format(time.RFC3339), l.Period.To.UTC().Format(time.RFC3339)))
	}
	r.event(be, "Warning", EventReasonContractCatchUpSkipped, fmt.Sprintf(
		"the account's previous plan already charged fixed fees from the contract's start, %s, to its subscription's, %s, so those days aren't charged again: %s",
		startsAt.Format(time.RFC3339), start.UTC().Format(time.RFC3339), strings.Join(names, "; ")))
	return true, nil
}

// subscriptionStart is when the subscription whose fee lines these are
// starts: where its first period does.
func subscriptionStart(lines []openmeter.FeeLineRef) time.Time {
	var start time.Time
	for _, ref := range lines {
		if start.IsZero() || ref.Line.Period.From.Before(start) {
			start = ref.Line.Period.From
		}
	}
	return start
}

// recurringFees are offer's Recurring pricings with something to charge.
func recurringFees(offer *billingv1alpha1.Offer) []billingv1alpha1.ServicePricingSnapshot {
	var out []billingv1alpha1.ServicePricingSnapshot
	for _, sp := range offer.Spec.ServicePricings {
		if sp.Spec.ChargeType != billingv1alpha1.ChargeTypeRecurring {
			continue
		}
		if zero, err := openmeter.IsZeroDecimal(sp.Spec.Amount); err == nil && zero {
			continue
		}
		out = append(out, sp)
	}
	return out
}

// firstFeeLine is the line for the first period of pricing's fee among the
// subscription's lines.
func firstFeeLine(lines []openmeter.FeeLineRef, pricing string) (openmeter.FeeLineRef, bool) {
	var first openmeter.FeeLineRef
	found := false
	for _, ref := range lines {
		if pricingFromDescription(ref.Line.Description) != pricing {
			continue
		}
		if !found || ref.Line.Period.From.Before(first.Line.Period.From) {
			first, found = ref, true
		}
	}
	return first, found
}

// catchUpLine is the catch-up line for sp's fee, whose first period
// OpenMeter charges on first: the fee's first period charged from startsAt,
// on billing dates counted from anchor, less what first charges. It's nil
// when there's nothing to catch up. The line is due with first, or now
// when first has already been invoiced.
func catchUpLine(sp billingv1alpha1.ServicePricingSnapshot, first openmeter.FeeLineRef, uid string,
	anchor, startsAt, now time.Time) (*openmeter.CatchUpLine, error) {
	line := first.Line
	if !line.Period.From.After(startsAt) {
		return nil, nil
	}
	amount, err := openmeter.MultiplyAmount(sp.Spec.Amount, feeQuantity(sp))
	if err != nil {
		return nil, err
	}
	whole, err := openmeter.FirstPeriodCharge(amount, anchor, intervalMonths(sp.Spec.Interval), startsAt, line.Period.To)
	if err != nil {
		return nil, err
	}
	charged, err := openmeter.FlatFeeLineAmount(line)
	if err != nil {
		return nil, err
	}
	diff, err := openmeter.SubtractAmounts(whole, charged)
	if err != nil {
		return nil, err
	}
	if d, err := decimal.NewFromString(diff); err != nil || !d.IsPositive() {
		return nil, err
	}
	var percent int32
	if sp.Discount != nil {
		percent = sp.Discount.Percentage
	}
	invoiceAt := line.InvoiceAt
	if !first.Pending() {
		invoiceAt = now
	}
	tax := line.TaxConfig
	if tax == nil && line.RateCard != nil {
		tax = line.RateCard.TaxConfig
	}
	return &openmeter.CatchUpLine{
		UID:                  uid,
		Pricing:              sp.Name,
		Currency:             string(line.Currency),
		Name:                 line.Name,
		Description:          line.Description,
		AmountBeforeDiscount: diff,
		DiscountPercent:      percent,
		From:                 startsAt,
		To:                   line.Period.From,
		InvoiceAt:            invoiceAt,
		TaxConfig:            tax,
	}, nil
}
