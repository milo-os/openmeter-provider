// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	om "github.com/openmeterio/openmeter/api/client/go"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

const (
	testNamespace   = "org-ns"
	testAccountName = "acct"
	testAccountUID  = "acct-uid"
	testBEName      = "entitlement"
)

// fakeSubscriptionClient records the subscription calls the controller makes.
type fakeSubscriptionClient struct {
	openmeter.Client // unimplemented methods panic if used

	calls       []string
	ensureCalls []openmeter.DesiredSubscription
	ensureFn    func(openmeter.DesiredSubscription) (openmeter.SubscriptionState, error)
	cancelFn    func(openmeter.CustomerKey) error
	endCalls    [][]openmeter.FeeEnd
	endFn       func([]openmeter.FeeEnd) (openmeter.FeeEndResult, error)

	// feeLines are the subscription's flat-fee lines OpenMeter holds, and
	// catchUps the catch-up lines created, by UID.
	feeLines []openmeter.FeeLineRef
	catchUps map[string]openmeter.CatchUpLine
	// invoiced is each InvoiceChargeLinesNow call's lines.
	invoiced [][]string
	// otherFeeLines are fee lines other subscriptions hold for the days
	// a catch-up would charge.
	otherFeeLines []om.InvoiceLine
	// created is every catch-up line created, by UID, in order.
	created []string
}

func (f *fakeSubscriptionClient) InvoiceChargeLinesNow(_ context.Context, _ openmeter.CustomerID, lineIDs ...string) error {
	f.invoiced = append(f.invoiced, lineIDs)
	return nil
}

func (f *fakeSubscriptionClient) GetCustomer(_ context.Context, key openmeter.CustomerKey) (om.Customer, error) {
	return om.Customer{Id: "cust-" + string(key)}, nil
}

func (f *fakeSubscriptionClient) SubscriptionFeeLines(_ context.Context, _ openmeter.CustomerID, subscriptionID string) ([]openmeter.FeeLineRef, error) {
	f.calls = append(f.calls, "SubscriptionFeeLines "+subscriptionID)
	return f.feeLines, nil
}

func (f *fakeSubscriptionClient) OtherFeeLines(context.Context, openmeter.CustomerID, string, time.Time, time.Time) ([]om.InvoiceLine, error) {
	return f.otherFeeLines, nil
}

func (f *fakeSubscriptionClient) FindCatchUpLine(_ context.Context, _ openmeter.CustomerID, uid string) (*openmeter.ChargeLineRef, error) {
	if line, ok := f.catchUps[uid]; ok {
		return &openmeter.ChargeLineRef{LineID: "line-" + uid, InvoiceStatus: om.InvoiceStatusGathering, InvoiceAt: line.InvoiceAt}, nil
	}
	return nil, nil
}

func (f *fakeSubscriptionClient) CreateCatchUpLine(_ context.Context, _ openmeter.CustomerID, line openmeter.CatchUpLine) (openmeter.ChargeLineRef, error) {
	if f.catchUps == nil {
		f.catchUps = map[string]openmeter.CatchUpLine{}
	}
	f.catchUps[line.UID] = line
	f.created = append(f.created, line.UID)
	return openmeter.ChargeLineRef{LineID: "line-" + line.UID, InvoiceStatus: om.InvoiceStatusGathering, InvoiceAt: line.InvoiceAt}, nil
}

func (f *fakeSubscriptionClient) EndFees(_ context.Context, subscriptionID string, fees []openmeter.FeeEnd, _ time.Time) (openmeter.FeeEndResult, error) {
	f.calls = append(f.calls, "EndFees "+subscriptionID)
	f.endCalls = append(f.endCalls, fees)
	if f.endFn != nil {
		return f.endFn(fees)
	}
	return openmeter.FeeEndResult{}, nil
}

func (f *fakeSubscriptionClient) EnsureSubscription(_ context.Context, d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
	f.calls = append(f.calls, "EnsureSubscription "+string(d.CustomerKey)+" "+d.PlanKey)
	f.ensureCalls = append(f.ensureCalls, d)
	if f.ensureFn != nil {
		return f.ensureFn(d)
	}
	return openmeter.SubscriptionState{
		Current: om.Subscription{
			Id:     "sub-1",
			Status: om.SubscriptionStatusActive,
			Plan:   &om.PlanReference{Key: d.PlanKey, Version: 1},
		},
		PlanVersion: 1,
	}, nil
}

func (f *fakeSubscriptionClient) CancelSubscriptions(_ context.Context, key openmeter.CustomerKey) error {
	f.calls = append(f.calls, "CancelSubscriptions "+string(key))
	if f.cancelFn != nil {
		return f.cancelFn(key)
	}
	return nil
}

func testAccount() *billingv1alpha1.BillingAccount {
	return &billingv1alpha1.BillingAccount{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testAccountName, UID: types.UID(testAccountUID)},
	}
}

// payingAccount is testAccount with billing reporting it can pay.
func payingAccount() *billingv1alpha1.BillingAccount {
	a := testAccount()
	a.Status.Conditions = []metav1.Condition{{
		Type: billingv1alpha1.BillingAccountConditionPaymentReady, Status: metav1.ConditionTrue, Reason: "PaymentMethodReady",
	}}
	return a
}

func deletingAccount() *billingv1alpha1.BillingAccount {
	a := testAccount()
	now := metav1.Now()
	a.DeletionTimestamp = &now
	a.Finalizers = []string{CustomerLinkFinalizer}
	return a
}

func testEntitlement(name, offer string) *billingv1alpha1.BillingEntitlement {
	return &billingv1alpha1.BillingEntitlement{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  testNamespace,
			Name:       name,
			UID:        types.UID(name + "-uid"),
			Generation: 1,
			Finalizers: []string{SubscriptionFinalizer},
		},
		Spec: billingv1alpha1.BillingEntitlementSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: testAccountName},
			OfferRef:          billingv1alpha1.OfferReference{Name: offer},
		},
	}
}

func deletingEntitlement(name string) *billingv1alpha1.BillingEntitlement {
	be := testEntitlement(name, "test-offer")
	now := metav1.Now()
	be.DeletionTimestamp = &now
	return be
}

func newEntitlementReconciler(t *testing.T, objs ...client.Object) (*BillingEntitlementReconciler, *fakeSubscriptionClient, *record.FakeRecorder) {
	t.Helper()
	k8s := fake.NewClientBuilder().
		WithScheme(newOfferScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&billingv1alpha1.BillingEntitlement{}).
		WithIndex(&billingv1alpha1.BillingEntitlement{}, EntitlementBillingAccountRefField, entitlementBillingAccountRef).
		WithIndex(&billingv1alpha1.BillingEntitlement{}, EntitlementOfferRefField, entitlementOfferRef).
		Build()
	omc := &fakeSubscriptionClient{}
	rec := record.NewFakeRecorder(50)
	return &BillingEntitlementReconciler{Client: k8s, OpenMeterClient: omc, Recorder: rec}, omc, rec
}

func reconcileEntitlement(t *testing.T, r *BillingEntitlementReconciler, name string) reconcile.Result {
	t.Helper()
	res, err := reconcileEntitlementErr(r, name)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

// reconcileEntitlementErr runs one reconcile and returns its error, for
// failures that are expected to surface as one.
func reconcileEntitlementErr(r *BillingEntitlementReconciler, name string) (reconcile.Result, error) {
	return r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: testNamespace, Name: name},
	})
}

func getEntitlement(t *testing.T, r *BillingEntitlementReconciler, name string) (*billingv1alpha1.BillingEntitlement, bool) {
	t.Helper()
	var be billingv1alpha1.BillingEntitlement
	err := r.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: name}, &be)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("get entitlement: %v", err)
	}
	return &be, true
}

func subscriptionCondition(t *testing.T, r *BillingEntitlementReconciler) *metav1.Condition {
	t.Helper()
	be, ok := getEntitlement(t, r, testBEName)
	if !ok {
		t.Fatal("entitlement not found")
	}
	return apimeta.FindStatusCondition(be.Status.Conditions, ConditionTypeOpenMeterSubscriptionSynced)
}

func assertCondition(t *testing.T, r *BillingEntitlementReconciler, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	c := subscriptionCondition(t, r)
	if c == nil {
		t.Fatalf("condition %s not set", ConditionTypeOpenMeterSubscriptionSynced)
	}
	if c.Status != status || c.Reason != reason {
		t.Fatalf("condition = %s/%s (%s), want %s/%s", c.Status, c.Reason, c.Message, status, reason)
	}
	return c
}

// ---------------------------------------------------------------------------
// Sync
// ---------------------------------------------------------------------------

func TestBillingEntitlement_AddsFinalizerFirst(t *testing.T) {
	be := testEntitlement(testBEName, "test-offer")
	be.Finalizers = nil
	r, omc, _ := newEntitlementReconciler(t, be, testAccount(), cpuOffer())

	reconcileEntitlement(t, r, testBEName)

	stored, _ := getEntitlement(t, r, testBEName)
	if !slices.Contains(stored.Finalizers, SubscriptionFinalizer) {
		t.Fatalf("finalizer not added: %v", stored.Finalizers)
	}
	if len(omc.calls) != 0 {
		t.Errorf("OpenMeter called before the finalizer was persisted: %v", omc.calls)
	}
}

func TestBillingEntitlement_SubscribesAccountToOfferPlan(t *testing.T) {
	r, omc, rec := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), testAccount(), cpuOffer())

	res := reconcileEntitlement(t, r, testBEName)

	if len(omc.ensureCalls) != 1 {
		t.Fatalf("EnsureSubscription calls = %v", omc.calls)
	}
	got := omc.ensureCalls[0]
	if got.CustomerKey != testAccountUID {
		t.Errorf("CustomerKey = %q, want the BillingAccount UID", got.CustomerKey)
	}
	if got.PlanKey != planKeyForOffer(cpuOffer()) {
		t.Errorf("PlanKey = %q, want %q", got.PlanKey, planKeyForOffer(cpuOffer()))
	}
	wantMeta := map[string]string{
		"miloapis.com/billing-entitlement": testNamespace + "/" + testBEName,
		"miloapis.com/billing-account":     testAccountName,
		"miloapis.com/offer-name":          "test-offer",
	}
	for k, v := range wantMeta {
		if got.Metadata[k] != v {
			t.Errorf("metadata[%s] = %q, want %q", k, got.Metadata[k], v)
		}
	}

	if want := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC); got.BillingAnchor == nil || !got.BillingAnchor.Equal(want) {
		t.Errorf("BillingAnchor = %v, want the 1st of a month (%s)", got.BillingAnchor, want)
	}

	c := assertCondition(t, r, metav1.ConditionTrue, conditionReasonSynced)
	if !strings.Contains(c.Message, "sub-1") || c.ObservedGeneration != 1 {
		t.Errorf("condition = %+v", c)
	}
	if res.RequeueAfter != subscriptionResyncAfter {
		t.Errorf("RequeueAfter = %v, want the resync interval", res.RequeueAfter)
	}
	if events := drainRecorder(rec); !containsEvent(events, EventReasonSynced) {
		t.Errorf("events = %v, want a Synced event", events)
	}

	// Steady state: no repeated event.
	reconcileEntitlement(t, r, testBEName)
	if events := drainRecorder(rec); len(events) != 0 {
		t.Errorf("steady state emitted events: %v", events)
	}
}

func TestBillingEntitlement_Contract(t *testing.T) {
	now := time.Date(2026, time.March, 18, 10, 30, 0, 0, time.UTC)
	contractEntitlement := func(startsAt time.Time) *billingv1alpha1.BillingEntitlement {
		be := testEntitlement(testBEName, "test-offer")
		be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(startsAt)}
		return be
	}

	t.Run("started today: subscribes, billing on the contract's day", func(t *testing.T) {
		startsAt := time.Date(2026, time.March, 18, 0, 0, 0, 0, time.UTC)
		r, omc, _ := newEntitlementReconciler(t, contractEntitlement(startsAt), testAccount(), cpuOffer())
		r.Now = func() time.Time { return now }

		reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 1 {
			t.Fatalf("EnsureSubscription calls = %v", omc.calls)
		}
		if got := omc.ensureCalls[0].BillingAnchor; got == nil || !got.Equal(startsAt) {
			t.Errorf("BillingAnchor = %v, want the contract start %s", got, startsAt)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonSynced)
	})

	t.Run("starts later: waits until the start without subscribing", func(t *testing.T) {
		startsAt := time.Date(2026, time.April, 18, 0, 0, 0, 0, time.UTC)
		r, omc, _ := newEntitlementReconciler(t, contractEntitlement(startsAt), testAccount(), cpuOffer())
		r.Now = func() time.Time { return now }

		res := reconcileEntitlement(t, r, testBEName)

		if len(omc.calls) != 0 {
			t.Errorf("OpenMeter called before the contract starts: %v", omc.calls)
		}
		c := assertCondition(t, r, metav1.ConditionFalse, conditionReasonContractNotStarted)
		if !strings.Contains(c.Message, "2026-04-18T00:00:00Z") {
			t.Errorf("condition message = %q, want the start date", c.Message)
		}
		if want := startsAt.Sub(now); res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %v, want %v (until the start)", res.RequeueAfter, want)
		}

		// On the start date it subscribes.
		r.Now = func() time.Time { return startsAt.Add(time.Second) }
		reconcileEntitlement(t, r, testBEName)
		if len(omc.ensureCalls) != 1 {
			t.Fatalf("EnsureSubscription calls on the start date = %v", omc.calls)
		}
		if got := omc.ensureCalls[0].BillingAnchor; got == nil || !got.Equal(startsAt) {
			t.Errorf("BillingAnchor = %v, want the contract start %s", got, startsAt)
		}
	})
}

// TestBillingEntitlement_ContractMoveAndAmend: an account moved onto a
// contract changes plan and billing day on the start date, and from then on
// a change of Offer waits for the end of the billing period.
func TestBillingEntitlement_ContractMoveAndAmend(t *testing.T) {
	startsAt := time.Date(2026, time.March, 18, 0, 0, 0, 0, time.UTC)
	now := startsAt.Add(time.Minute)
	be := testEntitlement(testBEName, "test-offer")
	be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(startsAt)}
	r, omc, _ := newEntitlementReconciler(t, be, testAccount(), cpuOffer())
	r.Now = func() time.Time { return now }

	// The start date: the plan changes now, onto the contract's day.
	reconcileEntitlement(t, r, testBEName)
	d := omc.ensureCalls[0]
	if !d.MoveAnchor || d.ChangeAtPeriodEnd || d.BillingAnchor == nil || !d.BillingAnchor.Equal(startsAt) {
		t.Fatalf("moving onto the contract: MoveAnchor %v, ChangeAtPeriodEnd %v, anchor %v; want a move to %s now",
			d.MoveAnchor, d.ChangeAtPeriodEnd, d.BillingAnchor, startsAt)
	}
	if d.StartsAt == nil || !d.StartsAt.Equal(startsAt) {
		t.Errorf("moving onto the contract: StartsAt %v, want the contract's start %s", d.StartsAt, startsAt)
	}
	got, _ := getEntitlement(t, r, testBEName)
	if v := got.Annotations[ContractStartedAnnotation]; v != "2026-03-18T00:00:00Z" {
		t.Fatalf("%s = %q, want the contract's start", ContractStartedAnnotation, v)
	}
	assertCondition(t, r, metav1.ConditionTrue, conditionReasonSynced)

	// An amendment: the change waits for the end of the billing period.
	periodEnd := time.Date(2026, time.April, 18, 0, 0, 0, 0, time.UTC)
	now = time.Date(2026, time.March, 25, 12, 0, 0, 0, time.UTC)
	omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
		return openmeter.SubscriptionState{
			Current:     om.Subscription{Id: "sub-1", Status: om.SubscriptionStatusActive, Plan: &om.PlanReference{Key: "old-plan", Version: 1}},
			PlanVersion: 1,
			ChangeAt:    &periodEnd,
		}, nil
	}
	res := reconcileEntitlement(t, r, testBEName)
	d = omc.ensureCalls[len(omc.ensureCalls)-1]
	if d.MoveAnchor || !d.ChangeAtPeriodEnd || d.ChangeDue != nil {
		t.Errorf("amending: MoveAnchor %v, ChangeAtPeriodEnd %v, ChangeDue %v; want the change at the period end", d.MoveAnchor, d.ChangeAtPeriodEnd, d.ChangeDue)
	}
	c := assertCondition(t, r, metav1.ConditionTrue, conditionReasonOfferChangeScheduled)
	if !strings.Contains(c.Message, "2026-04-18T00:00:00Z") {
		t.Errorf("condition message = %q, want when it changes", c.Message)
	}
	if want := subscriptionResyncAfter; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want the resync %v (the change is weeks away)", res.RequeueAfter, want)
	}
	got, _ = getEntitlement(t, r, testBEName)
	if v := got.Annotations[OfferChangeAtAnnotation]; v != "2026-04-18T00:00:00Z" {
		t.Errorf("%s = %q, want the period end", OfferChangeAtAnnotation, v)
	}

	// Shortly before the end it comes back just after the boundary, and
	// says when the change was due.
	now = periodEnd.Add(-time.Minute)
	res = reconcileEntitlement(t, r, testBEName)
	if want := time.Minute + changeAtPeriodEndDelay; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want %v (just after the boundary)", res.RequeueAfter, want)
	}
	if d = omc.ensureCalls[len(omc.ensureCalls)-1]; d.ChangeDue == nil || !d.ChangeDue.Equal(periodEnd) {
		t.Errorf("ChangeDue = %v, want %s", d.ChangeDue, periodEnd)
	}

	// Once the change is made, the due date goes.
	omc.ensureFn = nil
	now = periodEnd.Add(changeAtPeriodEndDelay)
	reconcileEntitlement(t, r, testBEName)
	got, _ = getEntitlement(t, r, testBEName)
	if _, ok := got.Annotations[OfferChangeAtAnnotation]; ok {
		t.Errorf("%s still set after the change", OfferChangeAtAnnotation)
	}
	if _, ok := got.Annotations[ContractStartedAnnotation]; !ok {
		t.Errorf("%s removed", ContractStartedAnnotation)
	}
	assertCondition(t, r, metav1.ConditionTrue, conditionReasonSynced)
}

func TestSubscriptionBillingAnchor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		terms   *billingv1alpha1.PaymentTerms
		wantDay int
	}{
		{"no terms bill on the 1st", nil, 1},
		{"terms without a day bill on the 1st", &billingv1alpha1.PaymentTerms{}, 1},
		{"the account's invoice day", &billingv1alpha1.PaymentTerms{InvoiceDayOfMonth: 15}, 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := testAccount()
			account.Spec.PaymentTerms = tc.terms
			got := subscriptionBillingAnchor(account)
			if want := time.Date(2025, time.January, tc.wantDay, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
				t.Errorf("anchor = %s, want %s", got, want)
			}
		})
	}
}

func TestBillingEntitlement_PendingMigration(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), testAccount(), cpuOffer())
	omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
		end := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
		return openmeter.SubscriptionState{
			Current: om.Subscription{Id: "sub-1", Status: om.SubscriptionStatusCanceled,
				Plan: &om.PlanReference{Key: d.PlanKey, Version: 1}, ActiveTo: &end},
			Pending: &om.Subscription{Id: "sub-2", Status: om.SubscriptionStatusScheduled,
				Plan: &om.PlanReference{Key: d.PlanKey, Version: 2}, ActiveFrom: end},
			PlanVersion: 2,
		}, nil
	}

	reconcileEntitlement(t, r, testBEName)

	c := assertCondition(t, r, metav1.ConditionTrue, conditionReasonMigrationScheduled)
	if !strings.Contains(c.Message, "migrating to version 2 at 2026-11-09T00:00:00Z") {
		t.Errorf("message = %q", c.Message)
	}
}

// accountWithPaymentReady is testAccount with billing's PaymentReady
// condition at status and reason.
func accountWithPaymentReady(status metav1.ConditionStatus, reason, message string) *billingv1alpha1.BillingAccount {
	a := testAccount()
	a.Status.Conditions = []metav1.Condition{{
		Type: billingv1alpha1.BillingAccountConditionPaymentReady, Status: status, Reason: reason, Message: message,
	}}
	return a
}

func TestBillingEntitlement_PaymentNotReadyFollowsBilling(t *testing.T) {
	expired := accountWithPaymentReady(metav1.ConditionFalse, "PaymentMethodDegraded", "the card has expired")
	terms := accountWithPaymentReady(metav1.ConditionTrue, "InvoiceTerms", "Billed by invoice.")
	// Terms published before PaymentReady catches up, or with no card
	// while billing can't read the default payment method.
	termsUnknown := accountWithPaymentReady(metav1.ConditionUnknown, "Unknown", "")
	termsUnknown.Status.PaymentArrangement = &billingv1alpha1.BillingAccountPaymentArrangement{
		Name: "terms", Type: billingv1alpha1.BillingArrangementTypeInvoice,
	}
	termsNoCondition := testAccount()
	termsNoCondition.Status.PaymentArrangement = termsUnknown.Status.PaymentArrangement
	scheduled := accountWithPaymentReady(metav1.ConditionFalse, "ArrangementScheduled", "Payment terms start later.")
	applied := accountWithPaymentReady(metav1.ConditionFalse, "ApplicationPending", "awaiting review")
	ended := accountWithPaymentReady(metav1.ConditionFalse, "ArrangementEnded", "terms ended")
	unknown := accountWithPaymentReady(metav1.ConditionUnknown, "Unknown", "")

	contract := &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))}
	for _, tc := range []struct {
		name     string
		account  *billingv1alpha1.BillingAccount
		contract *billingv1alpha1.BillingContract
		want     bool
	}{
		{"no PaymentReady condition", testAccount(), nil, true},
		{"card expired", expired, nil, true},
		{"PaymentReady unknown", unknown, nil, true},
		{"terms applied for, not granted", applied, nil, true},
		{"terms ended", ended, nil, true},
		{"card ready", payingAccount(), nil, false},
		{"active terms", terms, nil, false},
		{"active terms, PaymentReady unknown", termsUnknown, nil, false},
		{"active terms, no PaymentReady yet", termsNoCondition, nil, false},
		{"active terms on a contract", terms, contract, false},
		{"terms scheduled, no contract", scheduled, nil, true},
		{"terms scheduled for a contract", scheduled, contract, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := testEntitlement(testBEName, "test-offer")
			be.Spec.Contract = tc.contract
			r, omc, _ := newEntitlementReconciler(t, be, tc.account, cpuOffer())
			r.Now = func() time.Time { return time.Date(2026, 3, 1, 0, 0, 1, 0, time.UTC) }
			var desired openmeter.DesiredSubscription
			omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
				desired = d
				return openmeter.SubscriptionState{}, &openmeter.PermanentError{Err: openmeter.ErrCustomerBillingNotReady}
			}
			_, _ = reconcileEntitlementErr(r, testBEName)
			if desired.PaymentNotReady != tc.want {
				t.Errorf("PaymentNotReady = %v, want %v", desired.PaymentNotReady, tc.want)
			}
			if tc.account == expired {
				c := assertCondition(t, r, metav1.ConditionFalse, conditionReasonCustomerBillingNotReady)
				if !strings.Contains(c.Message, "PaymentReady is False (PaymentMethodDegraded): the card has expired") {
					t.Errorf("message = %q, want billing's reason", c.Message)
				}
			}
		})
	}
}

func TestBillingEntitlement_EnsureFailures(t *testing.T) {
	failedOffer := cpuOffer()
	failedOffer.Status.Conditions = []metav1.Condition{{
		Type: ConditionTypeOpenMeterPlanSynced, Status: metav1.ConditionFalse,
		Reason: conditionReasonInvalidPricing, Message: "rates overlap",
	}}

	tests := []struct {
		name        string
		offer       *billingv1alpha1.Offer
		account     *billingv1alpha1.BillingAccount
		err         error
		wantReason  string
		wantRequeue time.Duration
		wantErr     bool
		wantMessage string
	}{
		{
			name:        "customer not created yet",
			err:         openmeter.ErrCustomerNotFound,
			wantReason:  conditionReasonCustomerNotSynced,
			wantRequeue: transientRequeueAfter,
		},
		{
			name:        "plan not published yet",
			err:         fmt.Errorf("plan: %w", openmeter.ErrPlanNotPublished),
			wantReason:  conditionReasonPlanNotPublished,
			wantRequeue: transientRequeueAfter,
			wantMessage: "no published OpenMeter plan yet",
		},
		{
			name:        "plan failed to sync quotes the Offer's reason",
			offer:       failedOffer,
			err:         openmeter.ErrPlanNotPublished,
			wantReason:  conditionReasonPlanNotPublished,
			wantRequeue: transientRequeueAfter,
			wantMessage: "InvalidPricing: rates overlap",
		},
		{
			name:        "OpenMeter refuses an account billing says can pay",
			account:     payingAccount(),
			err:         &openmeter.PermanentError{Err: fmt.Errorf("%w: no stripe data", openmeter.ErrCustomerBillingNotReady), StatusCode: 409},
			wantReason:  conditionReasonCustomerBillingNotReady,
			wantRequeue: customerBillingNotReadyRequeueAfter,
			wantMessage: "default payment method",
		},
		{
			// The BillingAccount watch requeues it once billing says it can pay.
			name:        "account can't pay yet",
			err:         &openmeter.PermanentError{Err: fmt.Errorf("%w: no payment method", openmeter.ErrCustomerBillingNotReady)},
			wantReason:  conditionReasonCustomerBillingNotReady,
			wantMessage: "once it has a default payment method or payment terms; billing hasn't reported whether it can pay",
		},
		{
			name:        "permanent OpenMeter error",
			err:         &openmeter.PermanentError{Err: errors.New("bad request"), StatusCode: 400},
			wantReason:  conditionReasonOpenMeterError,
			wantErr:     true,
			wantMessage: syncReasonPermanent + ":",
		},
		{
			name:        "transient OpenMeter error",
			err:         &openmeter.TransientError{Err: errors.New("unavailable"), StatusCode: 503},
			wantReason:  conditionReasonOpenMeterError,
			wantErr:     true,
			wantMessage: syncReasonTransient + ":",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			offer := tt.offer
			if offer == nil {
				offer = cpuOffer()
			}
			account := tt.account
			if account == nil {
				account = testAccount()
			}
			r, omc, rec := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), account, offer)
			omc.ensureFn = func(openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
				return openmeter.SubscriptionState{}, tt.err
			}

			// Waiting on another object requeues without an error; an
			// OpenMeter failure is returned for controller-runtime to count
			// and retry with backoff.
			res, err := reconcileEntitlementErr(r, testBEName)
			if tt.wantErr != (err != nil) {
				t.Fatalf("Reconcile error = %v, want error: %v", err, tt.wantErr)
			}
			if tt.wantErr && !errors.Is(err, tt.err) {
				t.Errorf("Reconcile error = %v, want it to wrap %v", err, tt.err)
			}

			c := assertCondition(t, r, metav1.ConditionFalse, tt.wantReason)
			if !strings.Contains(c.Message, tt.wantMessage) {
				t.Errorf("message = %q, want it to contain %q", c.Message, tt.wantMessage)
			}
			if res.RequeueAfter != tt.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tt.wantRequeue)
			}
			if events := drainRecorder(rec); !containsEvent(events, EventReasonSyncFailed) {
				t.Errorf("events = %v, want SyncFailed", events)
			}
			_, _ = reconcileEntitlementErr(r, testBEName)
			if events := drainRecorder(rec); len(events) != 0 {
				t.Errorf("unchanged failure re-emitted events: %v", events)
			}
		})
	}
}

func TestBillingEntitlement_WaitsWithoutTouchingSubscription(t *testing.T) {
	draft := cpuOffer()
	draft.Spec.LaunchStage = billingv1alpha1.OfferLaunchStageDraft

	tests := []struct {
		name       string
		objs       []client.Object
		wantReason string
	}{
		{"billing account missing", []client.Object{cpuOffer()}, conditionReasonBillingAccountNotFound},
		{"offer missing", []client.Object{testAccount()}, conditionReasonOfferNotFound},
		{"offer not GA", []client.Object{testAccount(), draft}, conditionReasonOfferNotAssignable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{testEntitlement(testBEName, "test-offer")}, tt.objs...)
			r, omc, _ := newEntitlementReconciler(t, objs...)

			res := reconcileEntitlement(t, r, testBEName)

			assertCondition(t, r, metav1.ConditionFalse, tt.wantReason)
			if len(omc.calls) != 0 {
				t.Errorf("OpenMeter calls = %v, want none (an existing subscription must be left alone)", omc.calls)
			}
			if res.RequeueAfter != 0 {
				t.Errorf("RequeueAfter = %v, want 0 (a watch brings it back)", res.RequeueAfter)
			}
		})
	}
}

func TestBillingEntitlement_DeletingAccountCancelsSubscription(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), deletingAccount(), cpuOffer())

	reconcileEntitlement(t, r, testBEName)

	if want := []string{"CancelSubscriptions " + testAccountUID}; !slices.Equal(omc.calls, want) {
		t.Errorf("calls = %v, want %v", omc.calls, want)
	}
	assertCondition(t, r, metav1.ConditionFalse, conditionReasonBillingAccountDeleting)
}

func TestBillingEntitlement_DeletingAccountCancelFailureRetries(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), deletingAccount(), cpuOffer())
	omc.cancelFn = func(openmeter.CustomerKey) error {
		return &openmeter.TransientError{Err: errors.New("unavailable")}
	}

	if _, err := reconcileEntitlementErr(r, testBEName); !openmeter.IsTransient(err) {
		t.Errorf("Reconcile error = %v, want the transient error returned for retry", err)
	}
	assertCondition(t, r, metav1.ConditionFalse, conditionReasonOpenMeterError)
}

// ---------------------------------------------------------------------------
// Delete
// ---------------------------------------------------------------------------

func TestBillingEntitlement_DeleteCancelsAndReleases(t *testing.T) {
	r, omc, rec := newEntitlementReconciler(t, deletingEntitlement(testBEName), testAccount(), cpuOffer())

	reconcileEntitlement(t, r, testBEName)

	if want := []string{"CancelSubscriptions " + testAccountUID}; !slices.Equal(omc.calls, want) {
		t.Errorf("calls = %v, want %v", omc.calls, want)
	}
	if _, ok := getEntitlement(t, r, testBEName); ok {
		t.Error("finalizer not released")
	}
	if events := drainRecorder(rec); !containsEvent(events, EventReasonDeleted) {
		t.Errorf("events = %v, want Deleted", events)
	}
}

func TestBillingEntitlement_DeleteHandsOverToSuccessor(t *testing.T) {
	successor := testEntitlement("successor", "other-offer")
	r, omc, _ := newEntitlementReconciler(t, deletingEntitlement(testBEName), successor, testAccount(), cpuOffer())

	reconcileEntitlement(t, r, testBEName)

	if len(omc.calls) != 0 {
		t.Errorf("calls = %v, want none: the successor changes the subscription instead", omc.calls)
	}
	if _, ok := getEntitlement(t, r, testBEName); ok {
		t.Error("finalizer not released")
	}
}

func TestBillingEntitlement_DeleteIgnoresDeletingSibling(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, deletingEntitlement(testBEName), deletingEntitlement("also-going"), testAccount())

	reconcileEntitlement(t, r, testBEName)

	if want := []string{"CancelSubscriptions " + testAccountUID}; !slices.Equal(omc.calls, want) {
		t.Errorf("calls = %v, want %v", omc.calls, want)
	}
}

func TestBillingEntitlement_DeleteWithoutAccountReleases(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, deletingEntitlement(testBEName))

	reconcileEntitlement(t, r, testBEName)

	if len(omc.calls) != 0 {
		t.Errorf("calls = %v, want none: a deleted account has no customer", omc.calls)
	}
	if _, ok := getEntitlement(t, r, testBEName); ok {
		t.Error("finalizer not released")
	}
}

func TestBillingEntitlement_DeleteCancelFailureKeepsFinalizer(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"transient", &openmeter.TransientError{Err: errors.New("unavailable")}},
		{"permanent", &openmeter.PermanentError{Err: errors.New("refused"), StatusCode: 400}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, omc, rec := newEntitlementReconciler(t, deletingEntitlement(testBEName), testAccount())
			omc.cancelFn = func(openmeter.CustomerKey) error { return tt.err }

			if _, err := reconcileEntitlementErr(r, testBEName); !errors.Is(err, tt.err) {
				t.Errorf("Reconcile error = %v, want it to wrap %v", err, tt.err)
			}
			be, ok := getEntitlement(t, r, testBEName)
			if !ok || !slices.Contains(be.Finalizers, SubscriptionFinalizer) {
				t.Fatal("finalizer released while the subscription may still bill")
			}
			if events := drainRecorder(rec); !containsEvent(events, EventReasonDeleteFailed) {
				t.Errorf("events = %v, want DeleteFailed", events)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Watches
// ---------------------------------------------------------------------------

func TestBillingEntitlement_WatchMappers(t *testing.T) {
	foreign := testEntitlement("foreign", "test-offer")
	foreign.Namespace = "other-ns"
	sibling := testEntitlement("sibling", "other-offer")
	r, _, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), sibling, foreign)
	ctx := context.Background()

	names := func(reqs []reconcile.Request) []string {
		out := make([]string, 0, len(reqs))
		for _, req := range reqs {
			out = append(out, req.Namespace+"/"+req.Name)
		}
		slices.Sort(out)
		return out
	}

	if got, want := names(r.entitlementsForOffer(ctx, baseOffer())), []string{
		testNamespace + "/" + testBEName, "other-ns/foreign",
	}; !slices.Equal(got, want) {
		t.Errorf("entitlementsForOffer = %v, want %v", got, want)
	}
	if got, want := names(r.entitlementsForAccount(ctx, testAccount())), []string{
		testNamespace + "/" + testBEName, testNamespace + "/sibling",
	}; !slices.Equal(got, want) {
		t.Errorf("entitlementsForAccount = %v, want %v (namespace-scoped)", got, want)
	}
	if got, want := names(r.siblingEntitlements(ctx, testEntitlement(testBEName, "test-offer"))), []string{
		testNamespace + "/sibling",
	}; !slices.Equal(got, want) {
		t.Errorf("siblingEntitlements = %v, want %v", got, want)
	}
}

// A subscription the provider creates or changes is recorded on the
// entitlement, so the account picks up the invoice OpenMeter issues for it
// within seconds; a pass that changed nothing records nothing.
func TestBillingEntitlement_RecordsSubscriptionChange(t *testing.T) {
	now := time.Date(2026, time.November, 12, 18, 47, 50, 0, time.UTC)
	r, omc, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), testAccount(), cpuOffer())
	r.Now = func() time.Time { return now }
	changed := true
	omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
		return openmeter.SubscriptionState{
			Current: om.Subscription{
				Id:     "sub-1",
				Status: om.SubscriptionStatusActive,
				Plan:   &om.PlanReference{Key: d.PlanKey, Version: 1},
			},
			PlanVersion: 1,
			Changed:     changed,
		}, nil
	}

	reconcileEntitlement(t, r, testBEName)
	be, _ := getEntitlement(t, r, testBEName)
	if got, want := be.Annotations[SubscriptionChangedAnnotation], "2026-11-12T18:47:50Z"; got != want {
		t.Fatalf("%s = %q, want %q", SubscriptionChangedAnnotation, got, want)
	}

	changed = false
	r.Now = func() time.Time { return now.Add(time.Hour) }
	reconcileEntitlement(t, r, testBEName)
	be, _ = getEntitlement(t, r, testBEName)
	if got, want := be.Annotations[SubscriptionChangedAnnotation], "2026-11-12T18:47:50Z"; got != want {
		t.Errorf("%s = %q after a pass that changed nothing, want it left at %q", SubscriptionChangedAnnotation, got, want)
	}
}

// A contract fee that runs for a set number of periods is ended once its
// last period is over: the controller asks for it with the fee's item key
// and end, counted from the contract's start, records what happened, and
// comes back when the fee's last period can start.
func TestBillingEntitlement_EndsFeesAfterTheirPeriods(t *testing.T) {
	now := time.Date(2027, time.January, 20, 9, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.November, 12, 0, 0, 0, 0, time.UTC)
	offer := cpuOffer()
	promo := billingv1alpha1.ServicePricingSnapshot{
		Name: "promo-fee", Periods: 3,
		Spec: billingv1alpha1.ServicePricingSpec{
			DisplayName: "Promo", ChargeType: billingv1alpha1.ChargeTypeRecurring,
			Amount: "100.00", Interval: billingv1alpha1.ChargeIntervalMonthly,
		},
	}
	offer.Spec.ServicePricings = append(offer.Spec.ServicePricings, promo)
	be := testEntitlement(testBEName, "test-offer")
	be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(start)}
	be.Annotations = map[string]string{ContractStartedAnnotation: start.Format(time.RFC3339)}

	endsAt := time.Date(2027, time.February, 12, 0, 0, 0, 0, time.UTC)

	t.Run("scheduled in its last period", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, be.DeepCopy(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.endFn = func(fees []openmeter.FeeEnd) (openmeter.FeeEndResult, error) {
			return openmeter.FeeEndResult{Scheduled: fees}, nil
		}
		reconcileEntitlement(t, r, testBEName)
		if len(omc.endCalls) != 1 || len(omc.endCalls[0]) != 1 {
			t.Fatalf("EndFees calls = %v, want one with the promo fee", omc.endCalls)
		}
		got := omc.endCalls[0][0]
		if got.ItemKey != flatFeeKey(promo) || !got.EndsAt.Equal(endsAt) {
			t.Errorf("fee end = %+v, want %s ending %s", got, flatFeeKey(promo), endsAt)
		}
		if !hasEventPrefix(rec, "Normal "+EventReasonFeeEndScheduled+" Promo's last period ends 2027-02-12T00:00:00Z") {
			t.Error("no FeeEndScheduled event")
		}
	})

	t.Run("comes back when its last period starts", func(t *testing.T) {
		r, omc, _ := newEntitlementReconciler(t, be.DeepCopy(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		// The last period starts sooner than the periodic resync.
		soon := now.Add(10 * time.Minute)
		omc.endFn = func([]openmeter.FeeEnd) (openmeter.FeeEndResult, error) {
			return openmeter.FeeEndResult{NextCheck: &soon}, nil
		}
		res := reconcileEntitlement(t, r, testBEName)
		if want := soon.Sub(now) + changeAtPeriodEndDelay; res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, want)
		}
	})

	t.Run("removed late and reported", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, be.DeepCopy(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.endFn = func(fees []openmeter.FeeEnd) (openmeter.FeeEndResult, error) {
			return openmeter.FeeEndResult{RemovedLate: fees}, nil
		}
		reconcileEntitlement(t, r, testBEName)
		if !hasEventPrefix(rec, "Warning "+EventReasonFeeEndedLate+" Promo should have stopped") {
			t.Error("no FeeEndedLate warning")
		}
	})

	t.Run("removed at once when an amended subscription starts after its end", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, be.DeepCopy(), testAccount(), offer.DeepCopy())
		later := time.Date(2027, time.November, 12, 0, 0, 5, 0, time.UTC)
		r.Now = func() time.Time { return later }
		omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
			return openmeter.SubscriptionState{
				Current: om.Subscription{Id: "sub-2", Status: om.SubscriptionStatusActive,
					ActiveFrom: time.Date(2027, time.November, 12, 0, 0, 0, 0, time.UTC),
					Plan:       &om.PlanReference{Key: d.PlanKey, Version: 1}},
				PlanVersion: 1,
			}, nil
		}
		omc.endFn = func(fees []openmeter.FeeEnd) (openmeter.FeeEndResult, error) {
			return openmeter.FeeEndResult{RemovedLate: fees}, nil
		}
		reconcileEntitlement(t, r, testBEName)
		if !hasEventPrefix(rec, "Normal "+EventReasonFeeEndedBeforeAmendment+" Promo's last period ended 2027-02-12T00:00:00Z") {
			t.Error("no FeeEndedBeforeAmendment event")
		}
	})

	// While an amendment waits, the subscription is on the previous
	// Offer's plan, and its fees end by the previous Offer's terms.
	amended := offer.DeepCopy()
	amended.Name, amended.UID = "amended-offer", types.UID("amended-uid")
	for i := range amended.Spec.ServicePricings {
		if amended.Spec.ServicePricings[i].Name == promo.Name {
			amended.Spec.ServicePricings[i].Periods = 6
		}
	}
	amending := be.DeepCopy()
	amending.Spec.OfferRef.Name = amended.Name
	waiting := func(omc *fakeSubscriptionClient, offerName string) {
		omc.ensureFn = func(openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
			changeAt := time.Date(2027, time.November, 12, 0, 0, 0, 0, time.UTC)
			return openmeter.SubscriptionState{
				Current: om.Subscription{Id: "sub-1", Status: om.SubscriptionStatusActive,
					ActiveFrom: start,
					Plan:       &om.PlanReference{Key: planKeyForOffer(offer), Version: 1},
					Metadata:   &om.Metadata{subscriptionMetadataOffer: offerName}},
				PlanVersion: 1,
				ChangeAt:    &changeAt,
			}, nil
		}
	}

	t.Run("by the subscribed Offer while an amendment waits", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, amending.DeepCopy(), testAccount(), offer.DeepCopy(), amended.DeepCopy())
		r.Now = func() time.Time { return now }
		waiting(omc, offer.Name)
		omc.endFn = func(fees []openmeter.FeeEnd) (openmeter.FeeEndResult, error) {
			return openmeter.FeeEndResult{Scheduled: fees}, nil
		}
		reconcileEntitlement(t, r, testBEName)
		if len(omc.endCalls) != 1 || len(omc.endCalls[0]) != 1 || !omc.endCalls[0][0].EndsAt.Equal(endsAt) {
			t.Fatalf("EndFees calls = %v, want the promo fee ending %s, by the previous Offer", omc.endCalls, endsAt)
		}
		if !hasEventPrefix(rec, "Normal "+EventReasonFeeEndScheduled+" Promo's last period ends 2027-02-12T00:00:00Z") {
			t.Error("no FeeEndScheduled event")
		}
	})

	t.Run("by the new Offer when the subscribed one is gone", func(t *testing.T) {
		r, omc, _ := newEntitlementReconciler(t, amending.DeepCopy(), testAccount(), amended.DeepCopy())
		r.Now = func() time.Time { return now }
		waiting(omc, offer.Name)
		reconcileEntitlement(t, r, testBEName)
		want := time.Date(2027, time.May, 12, 0, 0, 0, 0, time.UTC)
		if len(omc.endCalls) != 1 || len(omc.endCalls[0]) != 1 || !omc.endCalls[0][0].EndsAt.Equal(want) {
			t.Fatalf("EndFees calls = %v, want the promo fee ending %s, by the new Offer", omc.endCalls, want)
		}
	})
}

// A contract the account moves onto after it started starts its
// subscription a little later, and the days before are added to each
// recurring fee's first period as a catch-up line: with the fee's first
// period, the two come to the fee charged from the contract's start.
func TestBillingEntitlement_ContractStartedLate(t *testing.T) {
	startsAt := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.December, 3, 18, 20, 0, 0, time.UTC)
	subscribedAt := now.Add(contractLateStartLead)
	firstBillingDate := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	fee := billingv1alpha1.ServicePricingSnapshot{
		Name: "metal-fee",
		Spec: billingv1alpha1.ServicePricingSpec{
			DisplayName: "Metal", ChargeType: billingv1alpha1.ChargeTypeRecurring,
			Amount: "3100.00", Interval: billingv1alpha1.ChargeIntervalMonthly,
		},
	}
	offer := cpuOffer()
	offer.Spec.ServicePricings = []billingv1alpha1.ServicePricingSnapshot{fee}
	contract := func() *billingv1alpha1.BillingEntitlement {
		be := testEntitlement(testBEName, "test-offer")
		be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(startsAt),
			BillingDay: billingv1alpha1.ContractBillingDayDayOfMonth, BillingDayOfMonth: 1}
		return be
	}
	subscribed := func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
		return openmeter.SubscriptionState{
			Current: om.Subscription{Id: "sub-2", Status: om.SubscriptionStatusScheduled, ActiveFrom: subscribedAt,
				Plan: &om.PlanReference{Key: d.PlanKey, Version: 1}},
			PlanVersion: 1,
			Changed:     true,
		}, nil
	}
	// OpenMeter's own first period: 3,100 for 18:20:30 on 3 December to 1
	// January, of 31 days.
	charged, err := openmeter.FirstPeriodCharge("3100.00", billingAnchorOn(1), 1, subscribedAt, firstBillingDate)
	if err != nil {
		t.Fatal(err)
	}
	description := "ServicePricing metal-fee"
	feeLine := func(status om.InvoiceStatus) openmeter.FeeLineRef {
		var price om.RateCardUsageBasedPrice
		if err := price.FromFlatPriceWithPaymentTerm(om.FlatPriceWithPaymentTerm{Type: om.FlatPriceWithPaymentTermTypeFlat, Amount: charged}); err != nil {
			t.Fatal(err)
		}
		return openmeter.FeeLineRef{InvoiceStatus: status, Line: om.InvoiceLine{
			Id: "fee-line", Name: "Metal", Description: &description, Currency: "USD",
			Period:    om.Period{From: subscribedAt, To: firstBillingDate},
			InvoiceAt: subscribedAt, Price: &price,
		}}
	}

	t.Run("starts late and catches up", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, contract(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)

		if d := omc.ensureCalls[0]; d.LateStartLead != contractLateStartLead {
			t.Errorf("LateStartLead = %v, want %v", d.LateStartLead, contractLateStartLead)
		}
		line, ok := omc.catchUps[testBEName+"-uid/metal-fee"]
		if !ok {
			t.Fatalf("no catch-up line; created %v", omc.catchUps)
		}
		// 29 of December's 31 days: 2,900.00 in all.
		want, _ := openmeter.SubtractAmounts("2900.00", charged)
		if line.AmountBeforeDiscount != want || !line.From.Equal(startsAt) || !line.To.Equal(subscribedAt) ||
			!line.InvoiceAt.Equal(subscribedAt) || line.Name != "Metal" || line.Description == nil || *line.Description != description {
			t.Errorf("catch-up = %+v, want %s from %s to %s, due with the fee", line, want, startsAt, subscribedAt)
		}
		if !hasEventPrefix(rec, "Normal "+EventReasonContractCatchUpCharged) {
			t.Error("no ContractCatchUpCharged event")
		}

		// Nothing is invoiced before the subscription starts; then the
		// fee's first period and its catch-up are, together.
		be, _ := getEntitlement(t, r, testBEName)
		if len(omc.invoiced) != 0 || be.Annotations[ContractCatchUpAnnotation] != "sub-2" {
			t.Fatalf("invoiced %v, %s %q before the subscription starts; want nothing yet",
				omc.invoiced, ContractCatchUpAnnotation, be.Annotations[ContractCatchUpAnnotation])
		}
		r.Now = func() time.Time { return subscribedAt.Add(5 * time.Second) }
		reconcileEntitlement(t, r, testBEName)
		want2 := []string{"fee-line", "line-" + testBEName + "-uid/metal-fee"}
		if len(omc.invoiced) != 1 || strings.Join(omc.invoiced[0], ",") != strings.Join(want2, ",") {
			t.Errorf("invoiced %v, want %v together", omc.invoiced, want2)
		}
		be, _ = getEntitlement(t, r, testBEName)
		if _, ok := be.Annotations[ContractCatchUpAnnotation]; ok {
			t.Errorf("%s left once the fee is caught up and invoiced", ContractCatchUpAnnotation)
		}
	})

	t.Run("waits for OpenMeter's first period", func(t *testing.T) {
		r, omc, _ := newEntitlementReconciler(t, contract(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		res := reconcileEntitlement(t, r, testBEName)
		if len(omc.catchUps) != 0 || res.RequeueAfter != contractCatchUpPoll {
			t.Errorf("catch-ups %v, requeue %v; want none yet, back in %v", omc.catchUps, res.RequeueAfter, contractCatchUpPoll)
		}
		be, _ := getEntitlement(t, r, testBEName)
		if be.Annotations[ContractCatchUpAnnotation] != "sub-2" {
			t.Errorf("%s = %q, want the subscription, sub-2", ContractCatchUpAnnotation, be.Annotations[ContractCatchUpAnnotation])
		}

		// Started, the account isn't moved again, and the catch-up goes on.
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)
		if len(omc.catchUps) != 1 {
			t.Errorf("catch-ups %v, want the fee's", omc.catchUps)
		}
	})

	t.Run("invoiced on its own when the first period went first", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, contract(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusIssued)}
		reconcileEntitlement(t, r, testBEName)
		if line := omc.catchUps[testBEName+"-uid/metal-fee"]; !line.InvoiceAt.Equal(now) {
			t.Errorf("catch-up due %s, want now, %s", line.InvoiceAt, now)
		}
		if !hasEventPrefix(rec, "Warning "+EventReasonContractCatchUpSeparate) {
			t.Error("no ContractCatchUpSeparate warning")
		}
	})

	t.Run("a fee billed in arrears doesn't hold up the first invoice", func(t *testing.T) {
		audit := billingv1alpha1.ServicePricingSnapshot{
			Name: "audit-fee", BillingTiming: billingv1alpha1.BillingTimingInArrears,
			Spec: billingv1alpha1.ServicePricingSpec{
				DisplayName: "Audit", ChargeType: billingv1alpha1.ChargeTypeRecurring,
				Amount: "900.00", Interval: billingv1alpha1.ChargeIntervalQuarterly,
			},
		}
		withAudit := offer.DeepCopy()
		withAudit.Spec.ServicePricings = append(withAudit.Spec.ServicePricings, audit)
		r, omc, _ := newEntitlementReconciler(t, contract(), testAccount(), withAudit)
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)

		// Started, with no first period for the audit fee yet: the first
		// invoice goes out, and the audit fee waits.
		r.Now = func() time.Time { return subscribedAt.Add(5 * time.Second) }
		res := reconcileEntitlement(t, r, testBEName)
		be, _ := getEntitlement(t, r, testBEName)
		// Looked at again by the hourly look or the resync, whichever is first.
		if len(omc.invoiced) != 1 || be.Annotations[ContractCatchUpAnnotation] != "sub-2;invoiced" ||
			res.RequeueAfter != min(contractCatchUpArrearsPoll, subscriptionResyncAfter) {
			t.Fatalf("invoiced %v, %s %q, requeue %v; want the first charges invoiced and the audit fee waiting",
				omc.invoiced, ContractCatchUpAnnotation, be.Annotations[ContractCatchUpAnnotation], res.RequeueAfter)
		}

		// OpenMeter works out the audit fee's first period: it's caught up,
		// due with it, and nothing is invoiced again.
		auditEnd := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
		var price om.RateCardUsageBasedPrice
		_ = price.FromFlatPriceWithPaymentTerm(om.FlatPriceWithPaymentTerm{Type: om.FlatPriceWithPaymentTermTypeFlat, Amount: "254.80"})
		auditDescription := "ServicePricing audit-fee"
		omc.feeLines = append(omc.feeLines, openmeter.FeeLineRef{InvoiceStatus: om.InvoiceStatusGathering, Line: om.InvoiceLine{
			Id: "audit-line", Name: "Audit", Description: &auditDescription, Currency: "USD",
			Period: om.Period{From: subscribedAt, To: auditEnd}, InvoiceAt: auditEnd, Price: &price,
		}})
		r.Now = func() time.Time { return subscribedAt.Add(15 * time.Minute) }
		reconcileEntitlement(t, r, testBEName)
		line, ok := omc.catchUps[testBEName+"-uid/audit-fee"]
		if !ok || !line.InvoiceAt.Equal(auditEnd) || len(omc.invoiced) != 1 {
			t.Errorf("audit catch-up %+v (%v), invoiced %v; want it due with its fee on %s, and no second invoice", line, ok, omc.invoiced, auditEnd)
		}
		be, _ = getEntitlement(t, r, testBEName)
		if _, ok := be.Annotations[ContractCatchUpAnnotation]; ok {
			t.Errorf("%s left once every fee is caught up", ContractCatchUpAnnotation)
		}
	})

	t.Run("not charged twice once the first invoice is too old to find", func(t *testing.T) {
		audit := billingv1alpha1.ServicePricingSnapshot{
			Name: "audit-fee", BillingTiming: billingv1alpha1.BillingTimingInArrears,
			Spec: billingv1alpha1.ServicePricingSpec{
				DisplayName: "Audit", ChargeType: billingv1alpha1.ChargeTypeRecurring,
				Amount: "900.00", Interval: billingv1alpha1.ChargeIntervalQuarterly,
			},
		}
		withAudit := offer.DeepCopy()
		withAudit.Spec.ServicePricings = append(withAudit.Spec.ServicePricings, audit)
		r, omc, _ := newEntitlementReconciler(t, contract(), testAccount(), withAudit)
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)
		r.Now = func() time.Time { return subscribedAt.Add(5 * time.Second) }
		reconcileEntitlement(t, r, testBEName)
		if len(omc.created) != 1 || len(omc.invoiced) != 1 {
			t.Fatalf("created %v, invoiced %v; want the metal fee's catch-up, invoiced", omc.created, omc.invoiced)
		}

		// Weeks on, with the audit fee still waiting, the first invoice has
		// left the page of recent invoices: neither the metal fee's first
		// period nor its catch-up can be found, and the earliest of its
		// periods left is next month's. It isn't caught up again.
		delete(omc.catchUps, testBEName+"-uid/metal-fee")
		next := feeLine(om.InvoiceStatusGathering)
		next.Line.Id = "fee-line-february"
		next.Line.Period = om.Period{From: firstBillingDate, To: firstBillingDate.AddDate(0, 1, 0)}
		next.Line.InvoiceAt = firstBillingDate
		omc.feeLines = []openmeter.FeeLineRef{next}
		r.Now = func() time.Time { return subscribedAt.AddDate(0, 0, 40) }
		reconcileEntitlement(t, r, testBEName)
		be, _ := getEntitlement(t, r, testBEName)
		if len(omc.created) != 1 || len(omc.invoiced) != 1 {
			t.Errorf("created %v, invoiced %v; want nothing more", omc.created, omc.invoiced)
		}
		if got := be.Annotations[ContractCatchUpFeesAnnotation]; got != "metal-fee" {
			t.Errorf("%s = %q, want the metal fee recorded as caught up", ContractCatchUpFeesAnnotation, got)
		}
	})

	t.Run("not charged again over the previous plan's fees", func(t *testing.T) {
		r, omc, rec := newEntitlementReconciler(t, contract(), testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		omc.otherFeeLines = []om.InvoiceLine{{Id: "old-fee", Name: "Pro plan",
			Period: om.Period{From: startsAt.AddDate(0, 0, -2), To: subscribedAt}}}
		reconcileEntitlement(t, r, testBEName)
		if len(omc.catchUps) != 0 || !hasEventPrefix(rec, "Warning "+EventReasonContractCatchUpSkipped) {
			t.Errorf("catch-ups %v; want none, and a ContractCatchUpSkipped warning", omc.catchUps)
		}
		// The fee's own first period is still invoiced when it starts.
		r.Now = func() time.Time { return subscribedAt.Add(5 * time.Second) }
		reconcileEntitlement(t, r, testBEName)
		if len(omc.invoiced) != 1 || strings.Join(omc.invoiced[0], ",") != "fee-line" {
			t.Errorf("invoiced %v, want the fee's first period alone", omc.invoiced)
		}
	})

	t.Run("left to staff when the contract charges one price at two locations", func(t *testing.T) {
		two := offer.DeepCopy()
		fee := *two.Spec.ServicePricings[0].DeepCopy()
		fee.Location, fee.Key = "chi-1", "metal-fee-chi-1"
		two.Spec.ServicePricings = append(two.Spec.ServicePricings, fee)
		r, omc, rec := newEntitlementReconciler(t, contract(), testAccount(), two)
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)
		if len(omc.catchUps) != 0 || !hasEventPrefix(rec, "Warning "+EventReasonContractCatchUpSeparate) {
			t.Errorf("catch-ups %v; want none, and a warning to charge them by hand", omc.catchUps)
		}
	})

	t.Run("on time", func(t *testing.T) {
		be := contract()
		be.Spec.Contract.StartsAt = metav1.NewTime(now.Truncate(time.Hour))
		r, omc, _ := newEntitlementReconciler(t, be, testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now.Truncate(time.Hour).Add(time.Minute) }
		reconcileEntitlement(t, r, testBEName)
		if d := omc.ensureCalls[0]; d.LateStartLead != 0 || len(omc.catchUps) != 0 {
			t.Errorf("LateStartLead %v, catch-ups %v; want neither", d.LateStartLead, omc.catchUps)
		}
	})

	t.Run("not again for a contract already started", func(t *testing.T) {
		be := contract()
		be.Annotations = map[string]string{ContractStartedAnnotation: startsAt.Format(time.RFC3339)}
		r, omc, _ := newEntitlementReconciler(t, be, testAccount(), offer.DeepCopy())
		r.Now = func() time.Time { return now }
		omc.ensureFn = subscribed
		omc.feeLines = []openmeter.FeeLineRef{feeLine(om.InvoiceStatusGathering)}
		reconcileEntitlement(t, r, testBEName)
		if d := omc.ensureCalls[0]; d.LateStartLead != 0 || len(omc.catchUps) != 0 {
			t.Errorf("LateStartLead %v, catch-ups %v; want neither", d.LateStartLead, omc.catchUps)
		}
	})
}

// A contract billed on the invoice day keeps the account's anchor, and one
// billed on a day of its own bills on that day; both still start from the
// contract's start.
func TestBillingEntitlement_ContractBilledOnASetDay(t *testing.T) {
	startsAt := time.Date(2026, time.March, 18, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		day     billingv1alpha1.ContractBillingDay
		ownDay  int32
		wantDay int
	}{
		{name: "the invoice day", day: billingv1alpha1.ContractBillingDayInvoiceDay, wantDay: 5},
		{name: "a day of its own", day: billingv1alpha1.ContractBillingDayDayOfMonth, ownDay: 20, wantDay: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			be := testEntitlement(testBEName, "test-offer")
			be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(startsAt),
				BillingDay: tc.day, BillingDayOfMonth: tc.ownDay}
			account := testAccount()
			account.Spec.PaymentTerms = &billingv1alpha1.PaymentTerms{InvoiceDayOfMonth: 5}
			r, omc, _ := newEntitlementReconciler(t, be, account, cpuOffer())
			r.Now = func() time.Time { return startsAt.Add(20 * time.Second) }
			reconcileEntitlement(t, r, testBEName)
			d := omc.ensureCalls[0]
			if d.BillingAnchor == nil || d.BillingAnchor.Day() != tc.wantDay {
				t.Errorf("billing anchor = %v, want the %d", d.BillingAnchor, tc.wantDay)
			}
			if d.StartsAt == nil || !d.StartsAt.Equal(startsAt) || d.LateStartLead != 0 {
				t.Errorf("starts at %v, late lead %v; want the contract's start, on time", d.StartsAt, d.LateStartLead)
			}
		})
	}
}

// hasEventPrefix reports whether the recorder holds an event starting with want.
func hasEventPrefix(rec *record.FakeRecorder, want string) bool {
	for {
		select {
		case e := <-rec.Events:
			if strings.HasPrefix(e, want) {
				return true
			}
		default:
			return false
		}
	}
}

// TestBillingEntitlement_Bridged: an account moved to another Offer in the
// middle of a billing period is on a bridge of the Offer's plan until the
// period ends; it's synced, says so, and comes back just after the end.
func TestBillingEntitlement_Bridged(t *testing.T) {
	r, omc, _ := newEntitlementReconciler(t, testEntitlement(testBEName, "test-offer"), testAccount(), cpuOffer())
	now := time.Date(2026, 11, 30, 23, 50, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	periodEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
		key := openmeter.BridgePlanKey(d.PlanKey, d.CustomerKey, periodEnd.AddDate(0, -1, 0))
		return openmeter.SubscriptionState{
			Current:      om.Subscription{Id: "sub-2", Status: om.SubscriptionStatusActive, Plan: &om.PlanReference{Key: key, Version: 1}},
			PlanVersion:  1,
			BridgedUntil: &periodEnd,
			Changed:      true,
		}, nil
	}

	res := reconcileEntitlement(t, r, testBEName)

	c := assertCondition(t, r, metav1.ConditionTrue, conditionReasonSynced)
	if !strings.Contains(c.Message, "continue from the usage earlier in this billing period") ||
		!strings.Contains(c.Message, "2026-12-01T00:00:00Z") {
		t.Errorf("message = %q, want the bridge and when it ends", c.Message)
	}
	if want := 10*time.Minute + changeAtPeriodEndDelay; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %v, want %v (just after the period ends)", res.RequeueAfter, want)
	}

	// A boundary already passed is retried soon, not dropped.
	now = periodEnd.Add(time.Minute)
	if res = reconcileEntitlement(t, r, testBEName); res.RequeueAfter != changeAtPeriodEndDelay {
		t.Errorf("RequeueAfter = %v after the boundary, want %v", res.RequeueAfter, changeAtPeriodEndDelay)
	}
}

func TestSubscribedOffer_Bridge(t *testing.T) {
	offer := cpuOffer()
	offer.UID = "11111111-2222-3333-4444-555555555555"
	previous := cpuOffer()
	previous.Name, previous.UID = "previous-offer", "66666666-7777-8888-9999-000000000000"
	r, _, _ := newEntitlementReconciler(t, offer, previous)

	// The subscription's metadata may still name the Offer it was moved
	// from; on a bridge of offer's plan, offer's terms apply.
	key := openmeter.BridgePlanKey(planKeyForOffer(offer), "cust", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	sub := om.Subscription{
		Plan:     &om.PlanReference{Key: key, Version: 1},
		Metadata: &om.Metadata{subscriptionMetadataOffer: previous.Name},
	}
	got, err := r.subscribedOffer(context.Background(), offer, sub)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != offer.Name {
		t.Errorf("subscribed offer = %s, want %s", got.Name, offer.Name)
	}
}
