// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	om "github.com/openmeterio/openmeter/api/client/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// A contract whose term is set to stop (term.atEnd Stop) stops charging on
// its stop date, and the account moves onto term.offerAfterRef, an ordinary
// Offer, from then (billing's docs/enhancements/contract-renewals.md):
//
//  1. In the contract's last month, the billing period that ends on the
//     stop date, the subscription is canceled timed at the stop, so
//     OpenMeter stops charging there even if the provider is down, and
//     charges nothing in advance after it (ContractStopAtAnnotation,
//     EventReasonContractStopScheduled).
//  2. A change to the term before the stop undoes the cancel: outside the
//     last month the subscription is converged as usual, which continues a
//     canceled subscription.
//  3. From the stop, the account is subscribed to offerAfterRef, billed on
//     its invoice day, once it can pay, without waiting for billing to move
//     offerRef (ContractStoppedAtAnnotation). A subscription found still
//     charging after the stop is canceled then, before offerAfterRef is
//     looked at, so a missing or unready Offer doesn't keep the contract
//     charging; a late cancel and a new subscription starting late are
//     reported (EventReasonContractStoppedLate).
//  4. From then on, the entitlement is handled as an account without a
//     contract: billing moving offerRef to offerAfterRef changes nothing,
//     and a later change of offerRef is immediate.
const (
	// ContractStopAtAnnotation records on a BillingEntitlement that its
	// subscription is canceled at the contract's stop (RFC 3339). Removed
	// when the cancel is undone, or once the account has moved.
	ContractStopAtAnnotation = "openmeter.miloapis.com/contractStopAt"
	// ContractStoppedAtAnnotation records on a BillingEntitlement that its
	// contract has stopped and the account was subscribed to the contract's
	// offerAfterRef, with the stop date as the value.
	ContractStoppedAtAnnotation = "openmeter.miloapis.com/contractStoppedAt"
)

// Event reasons for a contract's stop.
const (
	// EventReasonContractStopScheduled: the subscription's cancel at the
	// contract's stop was sent to OpenMeter.
	EventReasonContractStopScheduled = "ContractStopScheduled"
	// EventReasonContractStopUndone: a cancel at the contract's stop was
	// undone because the term changed before the stop.
	EventReasonContractStopUndone = "ContractStopUndone"
	// EventReasonContractStopped: the account was subscribed to the Offer
	// its contract stops to.
	EventReasonContractStopped = "ContractStopped"
	// EventReasonContractStoppedLate: the stop wasn't made on time, either
	// because the contract's subscription was still charging after it, or
	// because the next subscription started late, leaving usage unbilled.
	EventReasonContractStoppedLate = "ContractStoppedLate"
)

const (
	conditionReasonContractStopScheduled = "ContractStopScheduled"
	conditionReasonContractStopping      = "ContractStopping"
)

// contractStopDate is when a contract set to stop stops: its term's
// stopsAt once it's month to month, otherwise the end of its term, counted
// as a monthly fee's periods are (billing's validation.ContractStopDate).
// It's the zero time when the contract isn't set to stop. invoiceDay is the
// account's; a contract billed on a set day counts from its first billing
// date (see contractSetBillingDay).
func contractStopDate(contract *billingv1alpha1.BillingContract, invoiceDay int) time.Time {
	if contract == nil || contract.Term == nil || contract.Term.AtEnd != billingv1alpha1.ContractTermAtEndStop ||
		contract.Term.OfferAfterRef == nil || contract.Term.Months <= 0 {
		return time.Time{}
	}
	if contract.Term.StopsAt != nil {
		return contract.Term.StopsAt.UTC()
	}
	from := contract.StartsAt.UTC()
	if day := contractSetBillingDay(contract, invoiceDay); day > 0 {
		from = nextBillingDate(from, day, billingv1alpha1.ChargeIntervalMonthly)
	}
	return feeEndsAt(from, billingv1alpha1.ChargeIntervalMonthly, contract.Term.Months)
}

// contractStopped reports whether the account has been moved off its
// stopped contract onto offerAfterRef, after which it's handled as an
// account without a contract.
func contractStopped(be *billingv1alpha1.BillingEntitlement) bool {
	_, ok := be.Annotations[ContractStoppedAtAnnotation]
	return ok
}

// stoppedOfferName is the Offer a stopped contract's account is billed on:
// offerAfterRef until billing has moved offerRef to it, then offerRef, which
// staff may change after.
func stoppedOfferName(be *billingv1alpha1.BillingEntitlement) string {
	if _, moved := be.Annotations[billingv1alpha1.BillingEntitlementContractStoppedAtAnnotation]; !moved &&
		be.Spec.Contract != nil && be.Spec.Contract.Term != nil && be.Spec.Contract.Term.OfferAfterRef != nil {
		return be.Spec.Contract.Term.OfferAfterRef.Name
	}
	return be.Spec.OfferRef.Name
}

// reconcileContractStop handles a contract set to stop, from its last month
// until the account is subscribed to offerAfterRef. done reports that it
// handled the entitlement and Reconcile returns its result; otherwise the
// subscription is converged as usual.
func (r *BillingEntitlementReconciler) reconcileContractStop(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	account *billingv1alpha1.BillingAccount,
	customerKey openmeter.CustomerKey,
) (result ctrl.Result, done bool, err error) {
	if contractStopped(be) {
		return ctrl.Result{}, false, nil
	}
	stop := contractStopDate(be.Spec.Contract, subscriptionBillingAnchor(account).Day())
	if stop.IsZero() {
		return ctrl.Result{}, false, nil
	}
	now := r.now()
	if now.Before(stop) {
		return r.scheduleContractStop(ctx, logger, be, customerKey, stop, now)
	}
	result, err = r.moveOffStoppedContract(ctx, logger, be, account, customerKey, stop, now)
	return result, true, err
}

// scheduleContractStop cancels the subscription at the stop during the
// contract's last month. Before then it leaves the subscription to be
// converged as usual.
func (r *BillingEntitlementReconciler) scheduleContractStop(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	customerKey openmeter.CustomerKey,
	stop, now time.Time,
) (ctrl.Result, bool, error) {
	schedule, err := r.OpenMeterClient.ScheduleContractStop(ctx, customerKey, stop)
	if err != nil {
		res, err := r.openMeterFailed(ctx, be, fmt.Errorf("cancel the subscription at the contract's stop: %w", err))
		return res, true, err
	}
	if !schedule.Scheduled && !schedule.AlreadyScheduled {
		// Not the last month yet, or nothing subscribed: converge as usual.
		return ctrl.Result{}, false, nil
	}
	if err := r.setContractStopAnnotations(ctx, be, stop.UTC().Format(time.RFC3339), ""); err != nil {
		return ctrl.Result{}, true, err
	}
	if schedule.Scheduled {
		logger.Info("canceled the subscription at the contract's stop", "stop", stop)
		r.event(be, "Normal", EventReasonContractStopScheduled, fmt.Sprintf(
			"the contract stops at %s; its subscription is canceled then, and the account moves onto Offer %q",
			stop.UTC().Format(time.RFC3339), be.Spec.Contract.Term.OfferAfterRef.Name))
	}
	msg := fmt.Sprintf("the contract stops at %s: its OpenMeter subscription is canceled then, and the account moves onto Offer %q",
		stop.UTC().Format(time.RFC3339), be.Spec.Contract.Term.OfferAfterRef.Name)
	if schedule.Subscription != nil {
		msg = fmt.Sprintf("OpenMeter subscription %s: %s", schedule.Subscription.Id, msg)
	}
	if _, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonContractStopScheduled, msg); err != nil {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{RequeueAfter: untilJustAfter(stop, now)}, true, nil
}

// moveOffStoppedContract stops the contract's subscription once the stop
// has passed, whatever the state of the Offer it moves onto, then
// subscribes the account to the contract's offerAfterRef: billed on the
// account's invoice day, from the stop when it's in time, once the Offer is
// GA and the account can pay.
func (r *BillingEntitlementReconciler) moveOffStoppedContract(
	ctx context.Context,
	logger logr.Logger,
	be *billingv1alpha1.BillingEntitlement,
	account *billingv1alpha1.BillingAccount,
	customerKey openmeter.CustomerKey,
	stop, now time.Time,
) (ctrl.Result, error) {
	offerName := be.Spec.Contract.Term.OfferAfterRef.Name
	var offer billingv1alpha1.Offer
	offerFound := true
	if err := r.Get(ctx, types.NamespacedName{Name: offerName}, &offer); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get offer: %w", err)
		}
		offerFound = false
	}
	planKey := ""
	if offerFound {
		planKey = planKeyForOffer(&offer)
	}
	onNext := func(sub om.Subscription) bool { return onNextOffer(sub, planKey, offerName) }

	// The contract stops charging first: the Offer it moves onto may be
	// missing or not ready yet, and waiting on it mustn't bill the contract
	// past its stop.
	subs, err := r.OpenMeterClient.ListSubscriptions(ctx, customerKey)
	if err != nil && !errors.Is(err, openmeter.ErrCustomerNotFound) {
		return r.openMeterFailed(ctx, be, fmt.Errorf("list subscriptions: %w", err))
	}
	canceledLate := false
	if live := openmeter.LiveSubscription(subs); live != nil && !onNext(*live) {
		// The contract's subscription is still charging: the provider missed
		// the last month, or the cancel was undone. Stop it now.
		if err := r.OpenMeterClient.CancelSubscriptions(ctx, customerKey); err != nil {
			return r.openMeterFailed(ctx, be, fmt.Errorf("cancel the stopped contract's subscription: %w", err))
		}
		canceledLate = true
		logger.Info("canceled the contract's subscription after its stop", "stop", stop, "subscriptionID", live.Id)
		r.event(be, "Warning", EventReasonContractStoppedLate, fmt.Sprintf(
			"the contract stopped at %s, but its subscription %s was still charging; it was canceled at %s, "+
				"and anything charged for after %s needs crediting",
			stop.UTC().Format(time.RFC3339), live.Id, now.UTC().Format(time.RFC3339), stop.UTC().Format(time.RFC3339)))
	}

	if !offerFound {
		return r.syncWaiting(ctx, be, conditionReasonOfferNotFound,
			fmt.Errorf("the contract stopped at %s and no longer charges, and Offer %q it moves onto was not found",
				stop.UTC().Format(time.RFC3339), offerName), 0)
	}
	if offer.Spec.LaunchStage != billingv1alpha1.OfferLaunchStageGA || len(offer.Spec.ServicePricings) == 0 {
		return r.syncWaiting(ctx, be, conditionReasonOfferNotAssignable,
			fmt.Errorf("the contract stopped at %s and no longer charges, and Offer %q it moves onto is not GA with a servicePricings snapshot",
				stop.UTC().Format(time.RFC3339), offerName), 0)
	}

	anchor := subscriptionBillingAnchor(account)
	desired := openmeter.DesiredSubscription{
		CustomerKey: customerKey,
		PlanKey:     planKey,
		Metadata: map[string]string{
			subscriptionMetadataEntitlement:    be.Namespace + "/" + be.Name,
			subscriptionMetadataBillingAccount: account.Name,
			subscriptionMetadataOffer:          offer.Name,
		},
		BillingAnchor: &anchor,
		// Timed at the stop when it's within OpenMeter's tolerance, so no
		// usage goes unbilled in between.
		StartsAt:        &stop,
		Now:             now,
		PaymentNotReady: !accountCanPay(account, be),
	}
	state, err := r.OpenMeterClient.EnsureSubscription(ctx, desired)
	if err != nil {
		reason := conditionReasonContractStopping
		switch {
		case errors.Is(err, openmeter.ErrCustomerNotFound):
			return r.syncWaiting(ctx, be, conditionReasonCustomerNotSynced,
				fmt.Errorf("OpenMeter customer for BillingAccount %q does not exist yet", account.Name), transientRequeueAfter)
		case errors.Is(err, openmeter.ErrPlanNotPublished):
			return r.syncWaiting(ctx, be, conditionReasonPlanNotPublished, planNotPublishedError(&offer), transientRequeueAfter)
		case errors.Is(err, openmeter.ErrCustomerBillingNotReady) && desired.PaymentNotReady:
			// Usage until the account can pay isn't billed: reported as late
			// once the subscription starts.
			return r.syncWaiting(ctx, be, reason, fmt.Errorf(
				"the contract stopped at %s, and the account moves onto Offer %q once it can pay: %w",
				stop.UTC().Format(time.RFC3339), offer.Name, paymentNotReadyError(account)), 0)
		case errors.Is(err, openmeter.ErrCustomerBillingNotReady):
			return r.syncWaiting(ctx, be, conditionReasonCustomerBillingNotReady,
				fmt.Errorf("OpenMeter cannot invoice BillingAccount %q yet: %w", account.Name, err), customerBillingNotReadyRequeueAfter)
		}
		return r.openMeterFailed(ctx, be, fmt.Errorf("subscribe to the Offer the contract stops to: %w", err))
	}

	// A gap between the contract's subscription ending and this one
	// starting is usage nobody billed.
	if ended := contractChargedUntil(subs, onNext, stop, now, canceledLate); state.Current.ActiveFrom.Sub(ended) > openmeter.ContractStartTolerance {
		r.event(be, "Warning", EventReasonContractStoppedLate, fmt.Sprintf(
			"the contract stopped at %s, and the account's subscription to Offer %q started at %s, %s after the contract's subscription ended; usage in between isn't billed",
			stop.UTC().Format(time.RFC3339), offer.Name, state.Current.ActiveFrom.UTC().Format(time.RFC3339),
			state.Current.ActiveFrom.Sub(ended).Round(time.Second)))
	}
	if err := r.setContractStopAnnotations(ctx, be, "", stop.UTC().Format(time.RFC3339)); err != nil {
		return ctrl.Result{}, err
	}
	if state.Changed {
		if err := r.recordSubscriptionChange(ctx, be, now); err != nil {
			logger.Error(err, "could not record the subscription change")
		}
	}
	logger.Info("contract stopped: subscribed the account to its next Offer", "stop", stop, "subscriptionID", state.Current.Id)
	r.event(be, "Normal", EventReasonContractStopped, fmt.Sprintf(
		"the contract stopped at %s; the account is subscribed to Offer %q (subscription %s)",
		stop.UTC().Format(time.RFC3339), offer.Name, state.Current.Id))
	if _, err := r.setSyncedCondition(ctx, be, metav1.ConditionTrue, conditionReasonSynced, subscriptionMessage(state)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: subscriptionResyncAfter}, nil
}

// onNextOffer reports whether sub is on the Offer a stopped contract moves
// onto: on its plan (planKey, empty when the Offer is gone) or made for it
// by name, so a subscription made before the Offer went isn't taken for the
// contract's.
func onNextOffer(sub om.Subscription, planKey, offerName string) bool {
	if planKey != "" && onPlan(sub, planKey) {
		return true
	}
	return sub.Metadata != nil && (*sub.Metadata)[subscriptionMetadataOffer] == offerName
}

// contractChargedUntil is when the stopped contract's subscription stopped
// charging: now when it was only just canceled, otherwise the stop or the
// latest end of a subscription not on the next Offer, if that's later.
func contractChargedUntil(subs []om.Subscription, onNext func(om.Subscription) bool, stop, now time.Time, canceledNow bool) time.Time {
	if canceledNow {
		return now
	}
	until := stop
	for _, s := range subs {
		if !onNext(s) && s.ActiveTo != nil && s.ActiveTo.After(until) {
			until = *s.ActiveTo
		}
	}
	return until
}

// onPlan reports whether a subscription is on planKey, or a bridge of it.
func onPlan(sub om.Subscription, planKey string) bool {
	if sub.Plan == nil {
		return false
	}
	if sub.Plan.Key == planKey {
		return true
	}
	bridged, ok := openmeter.BridgedPlanKey(sub.Plan.Key)
	return ok && bridged == planKey
}

// setContractStopAnnotations sets ContractStopAtAnnotation and
// ContractStoppedAtAnnotation to the given values, removing each that's
// empty, and patches the entitlement when they change.
func (r *BillingEntitlementReconciler) setContractStopAnnotations(ctx context.Context, be *billingv1alpha1.BillingEntitlement, stopAt, stoppedAt string) error {
	want := map[string]string{ContractStopAtAnnotation: stopAt, ContractStoppedAtAnnotation: stoppedAt}
	base := be.DeepCopy()
	changed := false
	for key, value := range want {
		current, has := be.Annotations[key]
		switch {
		case value != "" && current != value:
			if be.Annotations == nil {
				be.Annotations = map[string]string{}
			}
			be.Annotations[key] = value
			changed = true
		case value == "" && has:
			delete(be.Annotations, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := r.Patch(ctx, be, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record the contract's stop: %w", err)
	}
	return nil
}

// forgetUndoneContractStop removes ContractStopAtAnnotation once the
// subscription has been converged as usual, which continued the canceled
// subscription: a subscription canceled at the stop is only left canceled
// in the contract's last month, which reconcileContractStop handles. So
// the term changed before the stop, and it's reported.
func (r *BillingEntitlementReconciler) forgetUndoneContractStop(ctx context.Context, be *billingv1alpha1.BillingEntitlement) error {
	stopAt, scheduled := be.Annotations[ContractStopAtAnnotation]
	if !scheduled {
		return nil
	}
	if err := r.setContractStopAnnotations(ctx, be, "", ""); err != nil {
		return err
	}
	r.event(be, "Normal", EventReasonContractStopUndone, fmt.Sprintf(
		"the contract no longer stops at %s; its subscription carries on", stopAt))
	return nil
}
