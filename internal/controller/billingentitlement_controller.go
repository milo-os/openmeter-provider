/*
Copyright 2026 Datum Technology Inc.

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, version 3.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU Affero General Public License for more details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// Billing builds and sends every invoice. OpenMeter only meters usage, and
// the provider no longer subscribes accounts to plans. What's left here is
// the condition billing reads before it invoices an account, and canceling
// any subscription made before billing took invoicing over that still runs.
//
// The condition says whether OpenMeter can still invoice the account:
//
//   - NeverSubscribed: OpenMeter has never had a subscription for it, so
//     billing invoices it from the start. Every new account is one.
//   - InvoicedByBilling: billing has switched it (its switch date is set)
//     and no OpenMeter subscription ran past the switch date.
//   - InvoiceRunSwitchMissed (False): a subscription ran past the switch
//     date, so OpenMeter invoiced months billing bills too. Billing holds
//     the account's invoices until staff credit them and annotate the
//     entitlement (InvoiceRunOverlapCreditedAnnotation).
//   - NotSwitched (False): OpenMeter invoiced the account, and billing hasn't
//     switched it. Billing switches only an account this reported in step
//     with its Offer, which it no longer does, so staff set the switch date
//     by hand: the day billing invoices it from.
const (
	billingEntitlementControllerName = "billingentitlement"

	// ConditionTypeOpenMeterSubscriptionSynced is this provider's condition
	// on a BillingEntitlement. Billing owns Ready, OfferAssigned and
	// InvoiceRun.
	ConditionTypeOpenMeterSubscriptionSynced = "OpenMeterSubscriptionSynced"

	// SubscriptionFinalizer is the finalizer the provider put on every
	// BillingEntitlement while it kept a subscription for each. It's taken
	// off: the provider no longer has one to cancel when one is deleted.
	SubscriptionFinalizer = "openmeter.miloapis.com/subscription"

	// InvoiceRunSwitchDateAnnotation is billing's record of the account's
	// switch date on its BillingEntitlement, as YYYY-MM-DD: the day billing
	// invoices it from.
	InvoiceRunSwitchDateAnnotation = "billing.miloapis.com/invoice-run-switch-date"

	// InvoiceRunOverlapCreditedAnnotation is set on a BillingEntitlement by
	// staff once they've credited what OpenMeter billed after a switch date
	// its subscription ran past. Until then the account's invoices stay
	// held (InvoiceRunSwitchMissed).
	InvoiceRunOverlapCreditedAnnotation = "openmeter.miloapis.com/invoice-run-overlap-credited"

	conditionReasonBillingAccountNotFound = "BillingAccountNotFound"
	conditionReasonOpenMeterError         = "OpenMeterError"
	// conditionReasonNeverSubscribed: OpenMeter has never had a
	// subscription for the account. Billing invoices it from the start.
	conditionReasonNeverSubscribed = "NeverSubscribed"
	// conditionReasonInvoicedByBilling: billing invoices the account from
	// its switch date, and no subscription ran past it.
	conditionReasonInvoicedByBilling = "InvoicedByBilling"
	// conditionReasonSwitchMissed: a subscription ran past the switch date.
	conditionReasonSwitchMissed = "InvoiceRunSwitchMissed"
	// conditionReasonNotSwitched: OpenMeter invoiced the account, and billing
	// hasn't switched it.
	conditionReasonNotSwitched = "NotSwitched"
	// conditionReasonSubscriptionRunning: a subscription is still running
	// after it was canceled.
	conditionReasonSubscriptionRunning = "SubscriptionRunning"
	// conditionReasonInvalidSwitchDate: the switch date can't be read.
	conditionReasonInvalidSwitchDate = "InvalidSwitchDate"

	// EventReasonSubscriptionCanceled: a subscription still running was
	// canceled.
	EventReasonSubscriptionCanceled = "SubscriptionCanceled"

	// subscriptionResyncAfter checks the account again for a subscription
	// made in OpenMeter directly.
	subscriptionResyncAfter = 30 * time.Minute
)

// BillingEntitlementReconciler reports on a BillingEntitlement whether
// OpenMeter can still invoice its account, and cancels any subscription the
// account's OpenMeter customer still has.
type BillingEntitlementReconciler struct {
	client.Client
	OpenMeterClient openmeter.Client
	Recorder        record.EventRecorder
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingentitlements,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingentitlements/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingentitlements/finalizers,verbs=update
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingaccounts,verbs=get;list;watch

// Reconcile reports on a single BillingEntitlement.
func (r *BillingEntitlementReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("billingEntitlement", req.Name, "namespace", req.Namespace)

	var be billingv1alpha1.BillingEntitlement
	if err := r.Get(ctx, req.NamespacedName, &be); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	logger = logger.WithValues("billingAccount", be.Spec.BillingAccountRef.Name)

	if controllerutil.ContainsFinalizer(&be, SubscriptionFinalizer) {
		base := be.DeepCopy()
		controllerutil.RemoveFinalizer(&be, SubscriptionFinalizer)
		if err := r.Patch(ctx, &be, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{}, nil
	}
	if !be.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	var account billingv1alpha1.BillingAccount
	if err := r.Get(ctx, types.NamespacedName{Namespace: be.Namespace, Name: be.Spec.BillingAccountRef.Name}, &account); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get billing account: %w", err)
		}
		// The BillingAccount watch requeues as soon as it appears.
		return ctrl.Result{}, r.setSyncedFalse(ctx, &be, conditionReasonBillingAccountNotFound,
			fmt.Errorf("BillingAccount %q not found", be.Spec.BillingAccountRef.Name))
	}
	if !account.DeletionTimestamp.IsZero() {
		// Its customer is being deleted, and any subscription with it.
		return ctrl.Result{}, nil
	}
	customerKey := openmeter.CustomerKey(account.UID)

	subs, err := r.listSubscriptions(ctx, customerKey)
	if err != nil {
		return r.openMeterFailed(ctx, &be, fmt.Errorf("list subscriptions: %w", err))
	}
	if live := liveSubscriptionIDs(subs); len(live) > 0 {
		if err := r.OpenMeterClient.CancelSubscriptions(ctx, customerKey); err != nil {
			return r.openMeterFailed(ctx, &be, fmt.Errorf("cancel subscriptions: %w", err))
		}
		logger.Info("canceled subscriptions still running", "subscriptions", live)
		r.event(&be, "Warning", EventReasonSubscriptionCanceled, fmt.Sprintf(
			"canceled OpenMeter subscriptions still running: %s; billing invoices the account, OpenMeter only meters it", strings.Join(live, ", ")))
		if subs, err = r.listSubscriptions(ctx, customerKey); err != nil {
			return r.openMeterFailed(ctx, &be, fmt.Errorf("list subscriptions: %w", err))
		}
		if live := liveSubscriptionIDs(subs); len(live) > 0 {
			return ctrl.Result{RequeueAfter: transientRequeueAfter}, r.setSyncedFalse(ctx, &be, conditionReasonSubscriptionRunning,
				fmt.Errorf("OpenMeter subscriptions still run after being canceled: %s", strings.Join(live, ", ")))
		}
	}

	status, reason, msg, err := subscriptionReport(&be, subs)
	if err != nil {
		return ctrl.Result{}, r.setSyncedFalse(ctx, &be, conditionReasonInvalidSwitchDate, err)
	}
	if status == metav1.ConditionFalse {
		err = r.setSyncedFalse(ctx, &be, reason, errors.New(msg))
	} else {
		_, err = r.setSyncedCondition(ctx, &be, status, reason, msg)
	}
	return ctrl.Result{RequeueAfter: subscriptionResyncAfter}, err
}

// listSubscriptions is every subscription of the customer, none if it
// doesn't exist yet.
func (r *BillingEntitlementReconciler) listSubscriptions(ctx context.Context, customerKey openmeter.CustomerKey) ([]om.Subscription, error) {
	subs, err := r.OpenMeterClient.ListSubscriptions(ctx, customerKey)
	if errors.Is(err, openmeter.ErrCustomerNotFound) {
		return nil, nil
	}
	return subs, err
}

// subscriptionReport is the condition for an account none of whose
// subscriptions still runs. err is set when its switch date can't be read.
func subscriptionReport(be *billingv1alpha1.BillingEntitlement, subs []om.Subscription) (
	status metav1.ConditionStatus, reason, msg string, err error) {
	v, switched := be.Annotations[InvoiceRunSwitchDateAnnotation]
	if !switched {
		if len(subs) == 0 {
			return metav1.ConditionTrue, conditionReasonNeverSubscribed,
				"billing invoices the account from the start; OpenMeter only meters its usage", nil
		}
		return metav1.ConditionFalse, conditionReasonNotSwitched, fmt.Sprintf(
			"OpenMeter invoiced the account until its subscription ended, and billing hasn't switched it. "+
				"Set %s to the day billing invoices it from", InvoiceRunSwitchDateAnnotation), nil
	}
	date, err := time.Parse(time.DateOnly, v)
	if err != nil {
		return "", "", "", fmt.Errorf("switch date %q isn't YYYY-MM-DD: %w", v, err)
	}
	day := date.Format(time.DateOnly)
	overlap := ranPastSwitch(subs, date)
	if _, credited := be.Annotations[InvoiceRunOverlapCreditedAnnotation]; overlap == nil || credited {
		return metav1.ConditionTrue, conditionReasonInvoicedByBilling,
			fmt.Sprintf("billing invoices the account from %s; OpenMeter only meters its usage", day), nil
	}
	return metav1.ConditionFalse, conditionReasonSwitchMissed, fmt.Sprintf(
		"OpenMeter's subscription %s ran past the switch date %s, so OpenMeter invoiced the account after it alongside billing, which holds its invoices. "+
			"Credit what OpenMeter billed after the switch date, then annotate this entitlement %s",
		overlap.Id, day, InvoiceRunOverlapCreditedAnnotation), nil
}

// ranPastSwitch is a subscription of the customer's that ran past the
// switch date. OpenMeter keeps ended subscriptions, so this stays true once
// it has been.
func ranPastSwitch(subs []om.Subscription, date time.Time) *om.Subscription {
	for i := range subs {
		if subs[i].ActiveTo == nil || subs[i].ActiveTo.After(date) {
			return &subs[i]
		}
	}
	return nil
}

// openMeterFailed records an OpenMeter failure, tagged with its
// classification, and returns it so controller-runtime logs it, counts it
// in controller_runtime_reconcile_errors_total and retries with backoff.
func (r *BillingEntitlementReconciler) openMeterFailed(
	ctx context.Context,
	be *billingv1alpha1.BillingEntitlement,
	err error,
) (ctrl.Result, error) {
	cause := fmt.Errorf("%s: %w", syncReason(err), err)
	if condErr := r.setSyncedFalse(ctx, be, conditionReasonOpenMeterError, cause); condErr != nil {
		return ctrl.Result{}, errors.Join(cause, condErr)
	}
	return ctrl.Result{}, cause
}

// setSyncedFalse sets the condition to False. The Warning event is only
// emitted when the condition changes.
func (r *BillingEntitlementReconciler) setSyncedFalse(
	ctx context.Context,
	be *billingv1alpha1.BillingEntitlement,
	reason string,
	cause error,
) error {
	changed, err := r.setSyncedCondition(ctx, be, metav1.ConditionFalse, reason, cause.Error())
	if err != nil {
		return err
	}
	if changed {
		r.event(be, "Warning", EventReasonSyncFailed, fmt.Sprintf("%s: %v", reason, cause))
	}
	return nil
}

// setSyncedCondition patches the OpenMeterSubscriptionSynced condition when
// it changes, with an optimistic lock so a concurrent status write by
// billing's controller is never clobbered.
func (r *BillingEntitlementReconciler) setSyncedCondition(
	ctx context.Context,
	be *billingv1alpha1.BillingEntitlement,
	status metav1.ConditionStatus,
	reason, message string,
) (bool, error) {
	base := be.DeepCopy()
	changed := apimeta.SetStatusCondition(&be.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeOpenMeterSubscriptionSynced,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: be.Generation,
	})
	if !changed {
		return false, nil
	}
	if err := r.Status().Patch(ctx, be, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, fmt.Errorf("patch billing entitlement status: %w", err)
	}
	return true, nil
}

func (r *BillingEntitlementReconciler) event(be *billingv1alpha1.BillingEntitlement, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Event(be, eventType, reason, message)
	}
}

// entitlementsForAccount enqueues the entitlements of a BillingAccount: its
// appearing or being deleted changes what's reported.
func (r *BillingEntitlementReconciler) entitlementsForAccount(ctx context.Context, obj client.Object) []reconcile.Request {
	var list billingv1alpha1.BillingEntitlementList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{EntitlementBillingAccountRefField: obj.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "list BillingEntitlements for watch")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: list.Items[i].Namespace,
			Name:      list.Items[i].Name,
		}})
	}
	return reqs
}

// SetupWithManager registers the BillingEntitlement reconciler. Its field
// index is installed by AddIndexers.
func (r *BillingEntitlementReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("openmeter-provider") //nolint:staticcheck // SA1019: GetEventRecorder (events/v1) is a larger migration.
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named(billingEntitlementControllerName).
		For(&billingv1alpha1.BillingEntitlement{}).
		Watches(&billingv1alpha1.BillingAccount{}, handler.EnqueueRequestsFromMapFunc(r.entitlementsForAccount)).
		Complete(r)
}
