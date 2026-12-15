// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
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
	// conditionReasonInvoicedByBilling: past the switch date. Billing
	// invoices the account, and OpenMeter only meters it.
	conditionReasonInvoicedByBilling = "InvoicedByBilling"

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
		_, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonInvoicedByBilling,
			fmt.Sprintf("billing invoices the account from %s; OpenMeter only meters its usage", day))
		return ctrl.Result{}, true, err
	}

	schedule, err := r.OpenMeterClient.ScheduleContractStop(ctx, customerKey, date)
	if err != nil {
		res, err := r.openMeterFailed(ctx, be, fmt.Errorf("cancel the subscription at the switch date: %w", err))
		return res, true, err
	}
	switch {
	case schedule.Scheduled || schedule.AlreadyScheduled:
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

// chargeAfterSwitch reports whether a charge for account would be invoiced
// after its switch date, so not by OpenMeter: its last invoice for the
// account is on the switch date, and billing invoices the account from it.
// A charge due on the switch date goes on OpenMeter's last invoice.
func chargeAfterSwitch(ctx context.Context, c client.Reader, account *billingv1alpha1.BillingAccount, invoiceAt time.Time) (time.Time, bool, error) {
	var list billingv1alpha1.BillingEntitlementList
	if err := c.List(ctx, &list, client.InNamespace(account.Namespace)); err != nil {
		return time.Time{}, false, fmt.Errorf("list billing entitlements: %w", err)
	}
	for i := range list.Items {
		be := &list.Items[i]
		if be.Spec.BillingAccountRef.Name != account.Name {
			continue
		}
		date, switched, err := switchDate(be)
		if err != nil {
			return time.Time{}, false, err
		}
		if switched && invoiceAt.After(date) {
			return date, true, nil
		}
	}
	return time.Time{}, false, nil
}
