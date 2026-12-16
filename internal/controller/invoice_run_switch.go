// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// Billing is taking over building invoices from OpenMeter (billing's
// billing-built invoices enhancement). When it switches an account it
// records the account's switch date on its BillingEntitlement: the
// account's next OpenMeter billing day. The account is split there:
// OpenMeter bills everything before it, and billing everything from it.
//
// So from the moment an account switches, its subscription is left as it
// is, except to cancel it at the switch date, as for a contract's stop.
// OpenMeter's last invoice, on the switch date, then bills the month in
// arrears and nothing in advance, and nothing it billed before is
// credited. After the switch date the account has no subscription, and
// never gets one again: OpenMeter only meters its usage.
//
// Where billing invoices new accounts (openMeter.newAccounts: Billing), an
// account that has never had a subscription never gets one, and there's
// nothing to split: billing takes it as its own from the start once this
// reports NeverSubscribed. One whose subscription has ended isn't new.
// OpenMeter has invoiced it, so it's converged as any other, onto the Offer
// its contract stopped to, say, until billing switches it.
//
// An account can also be split on a day that isn't an OpenMeter billing
// day, when staff ask for it (EndOnSwitchDateAnnotation). OpenMeter only
// cancels a subscription between billing days immediately, so it's ended in
// the last minutes before the switch date. OpenMeter then invoices usage up
// to there and billing from the switch date, so none is billed twice, and
// what's used in those minutes isn't billed. A fee period that began before
// the switch date stays OpenMeter's: it doesn't credit one it has invoiced
// in advance, and billing bills the fee from its next period.
const (
	// InvoiceRunSwitchDateAnnotation is billing's record of the account's
	// switch date on its BillingEntitlement, as YYYY-MM-DD.
	InvoiceRunSwitchDateAnnotation = "billing.miloapis.com/invoice-run-switch-date"

	// conditionReasonSwitchScheduled: the subscription is canceled at the
	// switch date.
	conditionReasonSwitchScheduled = "InvoiceRunSwitchScheduled"
	// conditionReasonSwitchWaiting: the subscription's current billing
	// period ends before the switch date, so it's canceled once the period
	// that ends there begins.
	conditionReasonSwitchWaiting = "InvoiceRunSwitchWaiting"
	// conditionReasonSwitchNotBillingDay: the subscription's billing period
	// doesn't end on the switch date, so it can't be canceled there without
	// splitting a period. Someone has to look.
	conditionReasonSwitchNotBillingDay = "InvoiceRunSwitchNotBillingDay"
	// conditionReasonInvoicedByBilling: past the switch date, with no
	// subscription running past it. Billing invoices the account, and
	// OpenMeter only meters it.
	conditionReasonInvoicedByBilling = "InvoicedByBilling"
	// conditionReasonNeverSubscribed: OpenMeter has never had a
	// subscription for the account, and won't: billing invoices it from the
	// start. Billing bills everything since then, so it's never said of an
	// account OpenMeter may have invoiced.
	conditionReasonNeverSubscribed = "NeverSubscribed"
	// conditionReasonSwitchMissed: past the switch date, OpenMeter's
	// subscription still runs. Billing holds the account's invoices.
	conditionReasonSwitchMissed = "InvoiceRunSwitchMissed"

	// InvoiceRunOverlapCreditedAnnotation is set on a BillingEntitlement by
	// staff once they've credited what OpenMeter billed after a switch date
	// its subscription ran past. Until then the account's invoices stay
	// held (InvoiceRunSwitchMissed).
	InvoiceRunOverlapCreditedAnnotation = "openmeter.miloapis.com/invoice-run-overlap-credited"

	// EndOnSwitchDateAnnotation is set to "true" on a BillingEntitlement by
	// staff to end its subscription on the switch date even when OpenMeter's
	// billing period doesn't end there.
	EndOnSwitchDateAnnotation = "openmeter.miloapis.com/end-on-switch-date"

	// endBeforeSwitch is how long before the switch date that subscription
	// is ended: enough for every account to be, and tried again, when many
	// switch on one day.
	endBeforeSwitch = 30 * time.Minute

	// EventReasonSwitchScheduled: the subscription was canceled at the
	// switch date.
	EventReasonSwitchScheduled = "InvoiceRunSwitchScheduled"
)

// switchDate is the account's switch date from its entitlement, when
// billing has switched it.
func switchDate(be *billingv1alpha1.BillingEntitlement) (time.Time, bool, error) {
	v, ok := be.Annotations[InvoiceRunSwitchDateAnnotation]
	if !ok {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.DateOnly, v)
	if err != nil {
		return time.Time{}, true, fmt.Errorf("switch date %q isn't YYYY-MM-DD: %w", v, err)
	}
	return t.UTC(), true, nil
}

// reconcileSwitched handles an account billing has switched, in place of
// converging its subscription. done is false for an account that hasn't
// switched.
func (r *BillingEntitlementReconciler) reconcileSwitched(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	customerKey openmeter.CustomerKey,
) (result ctrl.Result, done bool, err error) {
	date, switched, err := switchDate(be)
	if !switched {
		return ctrl.Result{}, false, nil
	}
	if err != nil {
		// Leave the subscription alone: converging it could undo a cancel.
		res, err := r.syncWaiting(ctx, be, conditionReasonSwitchNotBillingDay, err, 0)
		return res, true, err
	}
	now := r.now()
	day := date.Format(time.DateOnly)
	if !now.Before(date) {
		return r.afterSwitch(ctx, logger, be, customerKey, date)
	}

	schedule, err := r.OpenMeterClient.ScheduleContractStop(ctx, customerKey, date)
	if err != nil {
		res, err := r.openMeterFailed(ctx, be, fmt.Errorf("cancel the subscription at the switch date: %w", err))
		return res, true, err
	}
	onBillingDay := schedule.Scheduled || schedule.AlreadyScheduled
	if be.Annotations[EndOnSwitchDateAnnotation] == "true" && schedule.Subscription != nil && !onBillingDay {
		res, err := r.endBeforeSwitchDate(ctx, logger, be, customerKey, date)
		return res, true, err
	}
	switch {
	case onBillingDay:
		if schedule.Scheduled {
			logger.Info("canceled the subscription at the switch date", "switchDate", day)
			r.event(be, "Normal", EventReasonSwitchScheduled, fmt.Sprintf(
				"billing invoices the account from %s; its OpenMeter subscription is canceled then", day))
		}
		msg := fmt.Sprintf("billing invoices the account from %s: OpenMeter's subscription %s is canceled then, and its last invoice bills what came before",
			day, schedule.Subscription.Id)
		if _, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonSwitchScheduled, msg); err != nil {
			return ctrl.Result{}, true, err
		}
		return ctrl.Result{RequeueAfter: untilJustAfter(date, now)}, true, nil
	case schedule.Subscription == nil:
		_, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonInvoicedByBilling,
			fmt.Sprintf("billing invoices the account from %s, and it has no OpenMeter subscription", day))
		return ctrl.Result{RequeueAfter: untilJustAfter(date, now)}, true, err
	case schedule.NextCheck != nil:
		msg := fmt.Sprintf("billing invoices the account from %s: OpenMeter's subscription is canceled then once its billing period ending there begins, on %s",
			day, schedule.NextCheck.UTC().Format(time.RFC3339))
		if _, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonSwitchWaiting, msg); err != nil {
			return ctrl.Result{}, true, err
		}
		return ctrl.Result{RequeueAfter: untilJustAfter(*schedule.NextCheck, now)}, true, nil
	default:
		res, err := r.syncWaiting(ctx, be, conditionReasonSwitchNotBillingDay, fmt.Errorf(
			"billing invoices the account from %s, but OpenMeter's subscription %s doesn't end a billing period then, so it can't be canceled there; OpenMeter would invoice the account on its own billing day as well",
			day, schedule.Subscription.Id), subscriptionResyncAfter)
		return res, true, err
	}
}

// endBeforeSwitchDate ends, in the last minutes before its switch date, the
// subscription of an account split between OpenMeter billing days. Until
// then it's reported as waiting: if it never ends, the account's invoices
// are held (see afterSwitch).
func (r *BillingEntitlementReconciler) endBeforeSwitchDate(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	customerKey openmeter.CustomerKey,
	date time.Time,
) (ctrl.Result, error) {
	now := r.now()
	day := date.Format(time.DateOnly)
	if from := date.Add(-endBeforeSwitch); now.Before(from) {
		_, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonSwitchWaiting, fmt.Sprintf(
			"billing invoices the account from %s: OpenMeter's subscription is ended just before, at %s",
			day, from.Format(time.RFC3339)))
		return ctrl.Result{RequeueAfter: untilJustAfter(from, now)}, err
	}
	if err := r.OpenMeterClient.CancelSubscriptions(ctx, customerKey); err != nil {
		return r.openMeterFailed(ctx, be, fmt.Errorf("end the subscription before the switch date: %w", err))
	}
	logger.Info("ended the subscription before the switch date", "switchDate", day)
	_, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonInvoicedByBilling,
		fmt.Sprintf("billing invoices the account from %s, and its OpenMeter subscription has ended", day))
	return ctrl.Result{RequeueAfter: untilJustAfter(date, now)}, err
}

// reconcileNeverSubscribed leaves an account that has never had a
// subscription without one, where billing invoices new accounts. done is
// false for one that has, even if it's ended, which goes on being converged
// until billing switches the account.
func (r *BillingEntitlementReconciler) reconcileNeverSubscribed(
	ctx context.Context,
	be *billingv1alpha1.BillingEntitlement,
	customerKey openmeter.CustomerKey,
) (done bool, err error) {
	if !r.BillingInvoicesNewAccounts {
		return false, nil
	}
	subs, err := r.OpenMeterClient.ListSubscriptions(ctx, customerKey)
	if err != nil && !errors.Is(err, openmeter.ErrCustomerNotFound) {
		// Not knowing isn't the same as having none.
		_, err := r.openMeterFailed(ctx, be, fmt.Errorf("list subscriptions: %w", err))
		return true, err
	}
	if len(subs) > 0 {
		return false, nil
	}
	_, err = r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonNeverSubscribed,
		"billing invoices the account from the start; OpenMeter only meters its usage")
	return true, err
}

// afterSwitch checks, once the switch date has passed, that OpenMeter's
// subscription ended on it. Billing freezes the account's invoices only
// once this reports InvoicedByBilling. A subscription still running past
// the switch date (its cancel was never scheduled, say, while the
// provider was down) invoices the account alongside billing: it's
// canceled at the end of its current billing period, the soonest that
// doesn't split a period, and the condition stays False so billing holds
// its invoices until someone credits what OpenMeter billed after the
// switch date.
func (r *BillingEntitlementReconciler) afterSwitch(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	customerKey openmeter.CustomerKey,
	date time.Time,
) (ctrl.Result, bool, error) {
	day := date.Format(time.DateOnly)
	subs, err := r.OpenMeterClient.ListSubscriptions(ctx, customerKey)
	if err != nil && !errors.Is(err, openmeter.ErrCustomerNotFound) {
		res, err := r.openMeterFailed(ctx, be, fmt.Errorf("list subscriptions after the switch date: %w", err))
		return res, true, err
	}
	overlap := ranPastSwitch(subs, date)
	live := openmeter.LiveSubscription(subs)
	if live != nil && live.ActiveTo != nil && !live.ActiveTo.After(date) {
		live = nil
	}
	_, credited := be.Annotations[InvoiceRunOverlapCreditedAnnotation]
	switch {
	case overlap == nil || (live == nil && credited):
		_, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonInvoicedByBilling,
			fmt.Sprintf("billing invoices the account from %s; OpenMeter only meters its usage", day))
		return ctrl.Result{}, true, err
	case live == nil:
		// It ended, but OpenMeter invoiced what came after the switch date,
		// which billing bills too: held until staff say it's credited.
		res, err := r.syncWaiting(ctx, be, conditionReasonSwitchMissed, fmt.Errorf(
			"OpenMeter's subscription %s ran past the switch date %s, so OpenMeter invoiced the account after it alongside billing, which holds its invoices. Credit what OpenMeter billed after the switch date, then annotate this entitlement %s",
			overlap.Id, day, InvoiceRunOverlapCreditedAnnotation), subscriptionResyncAfter)
		return res, true, err
	}

	// Still running: OpenMeter has more to invoice, so a credit marked now
	// can't cover it. The mark is taken off, and only one made after the
	// subscription ends releases the account.
	if credited {
		base := be.DeepCopy()
		delete(be.Annotations, InvoiceRunOverlapCreditedAnnotation)
		if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, true, fmt.Errorf("remove the overlap credited mark while the subscription still runs: %w", err)
		}
		logger.Info("removed an overlap credited mark set while the subscription still runs", "switchDate", day)
	}

	// Asked for a stop far off, it reports when the current period ends;
	// asked for that, it cancels there.
	ends := "it couldn't be canceled"
	schedule, err := r.OpenMeterClient.ScheduleContractStop(ctx, customerKey, date.AddDate(100, 0, 0))
	if err == nil && schedule.NextCheck != nil {
		end := *schedule.NextCheck
		if schedule, err = r.OpenMeterClient.ScheduleContractStop(ctx, customerKey, end); err == nil && (schedule.Scheduled || schedule.AlreadyScheduled) {
			ends = "it's canceled at the end of its current billing period, " + end.UTC().Format(time.RFC3339)
			if schedule.Scheduled {
				logger.Info("canceled a subscription still running past the switch date", "switchDate", day, "at", end)
			}
		}
	}
	if err != nil {
		res, err := r.openMeterFailed(ctx, be, fmt.Errorf("cancel the subscription still running past the switch date: %w", err))
		return res, true, err
	}
	res, err := r.syncWaiting(ctx, be, conditionReasonSwitchMissed, fmt.Errorf(
		"OpenMeter's subscription %s still runs past the switch date %s, so OpenMeter invoices the account alongside billing, which holds its invoices; %s. Once it has ended and sent its last invoice, this says what to credit",
		live.Id, day, ends), subscriptionResyncAfter)
	return res, true, err
}

// ranPastSwitch is a subscription of the customer's that ran past the
// switch date, whatever its status now: one still running, or one that was
// canceled late and has since ended. OpenMeter keeps ended subscriptions,
// so this stays true once it has been.
func ranPastSwitch(subs []om.Subscription, date time.Time) *om.Subscription {
	for i := range subs {
		if subs[i].ActiveTo == nil || subs[i].ActiveTo.After(date) {
			return &subs[i]
		}
	}
	return nil
}
