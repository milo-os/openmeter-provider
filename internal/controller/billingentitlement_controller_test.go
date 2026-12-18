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
	"slices"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// subscriptionsClient is an OpenMeter with the customer's subscriptions.
type subscriptionsClient struct {
	openmeter.Client

	// subs is nil for a customer that doesn't exist yet.
	subs      []om.Subscription
	listErr   error
	cancelErr error
	// stayLive keeps canceled subscriptions live.
	stayLive bool
	cancels  int
}

func (f *subscriptionsClient) ListSubscriptions(_ context.Context, _ openmeter.CustomerKey) ([]om.Subscription, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.subs == nil {
		return nil, openmeter.ErrCustomerNotFound
	}
	return slices.Clone(f.subs), nil
}

func (f *subscriptionsClient) CancelSubscriptions(_ context.Context, _ openmeter.CustomerKey) error {
	f.cancels++
	if f.cancelErr != nil {
		return f.cancelErr
	}
	if f.stayLive {
		return nil
	}
	end := switchDay.Add(48 * time.Hour)
	for i := range f.subs {
		switch f.subs[i].Status {
		case om.SubscriptionStatusActive, om.SubscriptionStatusCanceled, om.SubscriptionStatusScheduled:
			f.subs[i].Status = om.SubscriptionStatusInactive
			f.subs[i].ActiveTo = &end
		}
	}
	return nil
}

var switchDay = time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC)

func endedSub(id string, to time.Time) om.Subscription {
	return om.Subscription{Id: id, Status: om.SubscriptionStatusInactive, ActiveTo: &to}
}

func liveSub(id string, status om.SubscriptionStatus) om.Subscription {
	return om.Subscription{Id: id, Status: status}
}

type entitlementHarness struct {
	r   *BillingEntitlementReconciler
	k8s client.Client
	omc *subscriptionsClient
	req reconcile.Request
}

func newEntitlementHarness(t *testing.T, omc *subscriptionsClient, mutate func(*billingv1alpha1.BillingEntitlement), objs ...client.Object) *entitlementHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	be := &billingv1alpha1.BillingEntitlement{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "acme-account", Generation: 1},
		Spec: billingv1alpha1.BillingEntitlementSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme-account"},
			OfferRef:          billingv1alpha1.OfferReference{Name: "payg"},
		},
	}
	if mutate != nil {
		mutate(be)
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{be}, objs...)...).
		WithStatusSubresource(&billingv1alpha1.BillingEntitlement{}).
		Build()
	return &entitlementHarness{
		r:   &BillingEntitlementReconciler{Client: k8s, OpenMeterClient: omc, Recorder: record.NewFakeRecorder(100)},
		k8s: k8s, omc: omc,
		req: reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "org-a", Name: "acme-account"}},
	}
}

func (h *entitlementHarness) get(t *testing.T) *billingv1alpha1.BillingEntitlement {
	t.Helper()
	var be billingv1alpha1.BillingEntitlement
	if err := h.k8s.Get(context.Background(), h.req.NamespacedName, &be); err != nil {
		t.Fatalf("get: %v", err)
	}
	return &be
}

func (h *entitlementHarness) condition(t *testing.T) *metav1.Condition {
	t.Helper()
	return apimeta.FindStatusCondition(h.get(t).Status.Conditions, ConditionTypeOpenMeterSubscriptionSynced)
}

func switchedOn(date string) func(*billingv1alpha1.BillingEntitlement) {
	return func(be *billingv1alpha1.BillingEntitlement) {
		be.Annotations = map[string]string{InvoiceRunSwitchDateAnnotation: date}
	}
}

// TestBillingEntitlement_Condition pins what billing reads. Billing invoices
// an account only while the condition is True with NeverSubscribed or
// InvoicedByBilling, and starts an account it invoices from the start on
// NeverSubscribed.
func TestBillingEntitlement_Condition(t *testing.T) {
	tests := []struct {
		name       string
		subs       []om.Subscription
		mutate     func(*billingv1alpha1.BillingEntitlement)
		wantStatus metav1.ConditionStatus
		wantReason string
		wantCancel bool
	}{
		{
			name:       "new account with no OpenMeter customer yet",
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNeverSubscribed,
		},
		{
			name:       "customer that never had a subscription",
			subs:       []om.Subscription{},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonNeverSubscribed,
		},
		{
			name:       "switched, its subscription ended on the switch date",
			subs:       []om.Subscription{endedSub("sub-1", switchDay)},
			mutate:     switchedOn("2026-12-18"),
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonInvoicedByBilling,
		},
		{
			name:       "switched by billing from the start, with no subscription",
			subs:       []om.Subscription{},
			mutate:     switchedOn("2027-01-01"),
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonInvoicedByBilling,
		},
		{
			name:       "switched, but its subscription ran past the switch date",
			subs:       []om.Subscription{endedSub("sub-1", switchDay.Add(time.Hour))},
			mutate:     switchedOn("2026-12-18"),
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonSwitchMissed,
		},
		{
			name: "switched, and what ran past the switch date is credited",
			subs: []om.Subscription{endedSub("sub-1", switchDay.Add(time.Hour))},
			mutate: func(be *billingv1alpha1.BillingEntitlement) {
				be.Annotations = map[string]string{
					InvoiceRunSwitchDateAnnotation:      "2026-12-18",
					InvoiceRunOverlapCreditedAnnotation: "true",
				}
			},
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonInvoicedByBilling,
		},
		{
			name:       "OpenMeter invoiced it, and billing hasn't switched it",
			subs:       []om.Subscription{endedSub("sub-1", switchDay)},
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonNotSwitched,
		},
		{
			name:       "a subscription still running is canceled",
			subs:       []om.Subscription{endedSub("sub-0", switchDay), liveSub("sub-1", om.SubscriptionStatusActive)},
			mutate:     switchedOn("2027-01-01"),
			wantStatus: metav1.ConditionTrue, wantReason: conditionReasonInvoicedByBilling,
			wantCancel: true,
		},
		{
			name:       "one canceled at the end of its period is canceled now",
			subs:       []om.Subscription{liveSub("sub-1", om.SubscriptionStatusCanceled)},
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonNotSwitched,
			wantCancel: true,
		},
		{
			name:       "an unreadable switch date",
			subs:       []om.Subscription{},
			mutate:     switchedOn("next week"),
			wantStatus: metav1.ConditionFalse, wantReason: conditionReasonInvalidSwitchDate,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			omc := &subscriptionsClient{subs: tt.subs}
			h := newEntitlementHarness(t, omc, tt.mutate, baseBillingAccount())
			if _, err := h.r.Reconcile(context.Background(), h.req); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			c := h.condition(t)
			if c == nil || c.Status != tt.wantStatus || c.Reason != tt.wantReason {
				t.Fatalf("condition = %+v, want %s/%s", c, tt.wantStatus, tt.wantReason)
			}
			if c.ObservedGeneration != 1 {
				t.Errorf("observedGeneration = %d, want 1", c.ObservedGeneration)
			}
			if (omc.cancels > 0) != tt.wantCancel {
				t.Errorf("canceled %d times, want a cancel: %v", omc.cancels, tt.wantCancel)
			}
		})
	}
}

func TestBillingEntitlement_SubscriptionStillRunningAfterCancel(t *testing.T) {
	omc := &subscriptionsClient{subs: []om.Subscription{liveSub("sub-1", om.SubscriptionStatusActive)}, stayLive: true}
	h := newEntitlementHarness(t, omc, switchedOn("2027-01-01"), baseBillingAccount())
	res, err := h.r.Reconcile(context.Background(), h.req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != transientRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, transientRequeueAfter)
	}
	if c := h.condition(t); c == nil || c.Status != metav1.ConditionFalse || c.Reason != conditionReasonSubscriptionRunning {
		t.Errorf("condition = %+v, want False/%s", c, conditionReasonSubscriptionRunning)
	}
}

func TestBillingEntitlement_OpenMeterFailures(t *testing.T) {
	down := &openmeter.TransientError{Err: errors.New("unavailable"), StatusCode: 503}
	for name, omc := range map[string]*subscriptionsClient{
		"list":   {listErr: down},
		"cancel": {subs: []om.Subscription{liveSub("sub-1", om.SubscriptionStatusActive)}, cancelErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEntitlementHarness(t, omc, nil, baseBillingAccount())
			if _, err := h.r.Reconcile(context.Background(), h.req); !errors.Is(err, down) {
				t.Fatalf("Reconcile error = %v, want it to wrap %v", err, down)
			}
			if c := h.condition(t); c == nil || c.Status != metav1.ConditionFalse || c.Reason != conditionReasonOpenMeterError {
				t.Errorf("condition = %+v, want False/%s", c, conditionReasonOpenMeterError)
			}
		})
	}
}

func TestBillingEntitlement_AccountNotFound(t *testing.T) {
	h := newEntitlementHarness(t, &subscriptionsClient{}, nil)
	if _, err := h.r.Reconcile(context.Background(), h.req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if c := h.condition(t); c == nil || c.Status != metav1.ConditionFalse || c.Reason != conditionReasonBillingAccountNotFound {
		t.Errorf("condition = %+v, want False/%s", c, conditionReasonBillingAccountNotFound)
	}
}

// TestBillingEntitlement_TakesOffTheSubscriptionFinalizer: the provider no
// longer has a subscription to cancel when an entitlement is deleted, so
// the finalizer it put on for one is taken off, deleting or not.
func TestBillingEntitlement_TakesOffTheSubscriptionFinalizer(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		omc := &subscriptionsClient{subs: []om.Subscription{}}
		h := newEntitlementHarness(t, omc, func(be *billingv1alpha1.BillingEntitlement) {
			be.Finalizers = []string{SubscriptionFinalizer, "billing.miloapis.com/other"}
			if deleting {
				now := metav1.Now()
				be.DeletionTimestamp = &now
			}
		}, baseBillingAccount())
		if _, err := h.r.Reconcile(context.Background(), h.req); err != nil {
			t.Fatalf("deleting=%v: Reconcile: %v", deleting, err)
		}
		if got := h.get(t).Finalizers; !slices.Equal(got, []string{"billing.miloapis.com/other"}) {
			t.Errorf("deleting=%v: finalizers = %v, want only billing's", deleting, got)
		}
	}
}

func TestBillingEntitlement_DeletingAccountIsLeftAlone(t *testing.T) {
	account := baseBillingAccount()
	now := metav1.Now()
	account.DeletionTimestamp = &now
	account.Finalizers = []string{CustomerLinkFinalizer}
	omc := &subscriptionsClient{subs: []om.Subscription{liveSub("sub-1", om.SubscriptionStatusActive)}}
	h := newEntitlementHarness(t, omc, nil, account)
	if _, err := h.r.Reconcile(context.Background(), h.req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if omc.cancels != 0 || h.condition(t) != nil {
		t.Errorf("cancels = %d, condition = %+v; want the account's own teardown to cancel it", omc.cancels, h.condition(t))
	}
}

func TestRanPastSwitch(t *testing.T) {
	if ranPastSwitch([]om.Subscription{endedSub("a", switchDay)}, switchDay) != nil {
		t.Error("a subscription ending on the switch date didn't run past it")
	}
	if got := ranPastSwitch([]om.Subscription{endedSub("a", switchDay), liveSub("b", om.SubscriptionStatusActive)}, switchDay); got == nil || got.Id != "b" {
		t.Errorf("ranPastSwitch = %+v, want b, which has no end", got)
	}
}
