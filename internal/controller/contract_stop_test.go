// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// stopFake adds the calls a contract's stop makes to fakeSubscriptionClient.
type stopFake struct {
	*fakeSubscriptionClient
	schedule  openmeter.ContractStopSchedule
	scheduled []time.Time
	subs      []om.Subscription
	listErr   error
}

func (f *stopFake) ScheduleContractStop(_ context.Context, _ openmeter.CustomerKey, stop time.Time) (openmeter.ContractStopSchedule, error) {
	f.calls = append(f.calls, "ScheduleContractStop")
	f.scheduled = append(f.scheduled, stop)
	return f.schedule, nil
}

func (f *stopFake) ListSubscriptions(context.Context, openmeter.CustomerKey) ([]om.Subscription, error) {
	f.calls = append(f.calls, "ListSubscriptions")
	return f.subs, f.listErr
}

// paygOffer is the Offer a stopped contract moves onto.
func paygOffer() *billingv1alpha1.Offer {
	o := cpuOffer()
	o.Name, o.UID = "payg", types.UID("payg-uid")
	return o
}

// stoppingEntitlement is on test-offer with a 12-month contract from 18
// March 2026, set to stop onto payg on 18 March 2027.
func stoppingEntitlement() *billingv1alpha1.BillingEntitlement {
	be := testEntitlement(testBEName, "test-offer")
	be.Spec.Contract = &billingv1alpha1.BillingContract{
		StartsAt: metav1.NewTime(time.Date(2026, time.March, 18, 0, 0, 0, 0, time.UTC)),
		Term: &billingv1alpha1.ContractTerm{
			Months: 12, AtEnd: billingv1alpha1.ContractTermAtEndStop,
			OfferAfterRef: &billingv1alpha1.OfferReference{Name: "payg"},
		},
	}
	be.Annotations = map[string]string{ContractStartedAnnotation: "2026-03-18T00:00:00Z"}
	return be
}

var testStop = time.Date(2027, time.March, 18, 0, 0, 0, 0, time.UTC)

func newStopReconciler(t *testing.T, be *billingv1alpha1.BillingEntitlement, account *billingv1alpha1.BillingAccount) (*BillingEntitlementReconciler, *stopFake, *record.FakeRecorder) {
	t.Helper()
	cpu := cpuOffer()
	r, omc, rec := newEntitlementReconciler(t, be, account, cpu, paygOffer())
	fake := &stopFake{fakeSubscriptionClient: omc}
	r.OpenMeterClient = fake
	return r, fake, rec
}

// stopEvents returns the events recorded so far, one per entry.
func stopEvents(rec *record.FakeRecorder) []string {
	if all := drainEvents(rec); all != "" {
		return strings.Split(all, "\n")
	}
	return nil
}

func TestContractStopDate(t *testing.T) {
	start := time.Date(2026, time.April, 18, 0, 0, 0, 0, time.UTC)
	stopsAt := metav1.NewTime(time.Date(2029, time.August, 18, 0, 0, 0, 0, time.UTC))
	payg := &billingv1alpha1.OfferReference{Name: "payg"}
	tests := []struct {
		name     string
		contract *billingv1alpha1.BillingContract
		want     time.Time
	}{
		{"no term", &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(start)}, time.Time{}},
		{"carries on", &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(start), Term: &billingv1alpha1.ContractTerm{Months: 36}}, time.Time{}},
		{"stops at the term's end", &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(start),
			Term: &billingv1alpha1.ContractTerm{Months: 36, AtEnd: billingv1alpha1.ContractTermAtEndStop, OfferAfterRef: payg}},
			time.Date(2029, time.April, 18, 0, 0, 0, 0, time.UTC)},
		{"stops at stopsAt once month to month", &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(start),
			Term: &billingv1alpha1.ContractTerm{Months: 36, AtEnd: billingv1alpha1.ContractTermAtEndStop, OfferAfterRef: payg, StopsAt: &stopsAt}},
			stopsAt.Time},
		{"billed on the invoice day, counted from the first billing date", &billingv1alpha1.BillingContract{
			StartsAt: metav1.NewTime(start), BillingDay: billingv1alpha1.ContractBillingDayInvoiceDay,
			Term: &billingv1alpha1.ContractTerm{Months: 12, AtEnd: billingv1alpha1.ContractTermAtEndStop, OfferAfterRef: payg}},
			time.Date(2027, time.May, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contractStopDate(tt.contract, 1); !got.Equal(tt.want) {
				t.Errorf("contractStopDate() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestBillingEntitlement_ContractStop(t *testing.T) {
	t.Run("before the last month it converges as usual", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		r.Now = func() time.Time { return testStop.AddDate(0, -2, 0) }

		reconcileEntitlement(t, r, testBEName)

		if !slices.Equal(omc.scheduled, []time.Time{testStop}) || len(omc.ensureCalls) != 1 {
			t.Fatalf("calls = %v, want the stop checked and the subscription converged", omc.calls)
		}
	})

	t.Run("in the last month it cancels at the stop and leaves the subscription alone", func(t *testing.T) {
		r, omc, rec := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		now := testStop.AddDate(0, 0, -10)
		r.Now = func() time.Time { return now }
		omc.schedule = openmeter.ContractStopSchedule{Scheduled: true, Subscription: &om.Subscription{Id: "sub-1"}}

		res := reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 0 || len(omc.endCalls) != 0 {
			t.Errorf("calls = %v, want nothing but the stop", omc.calls)
		}
		be, _ := getEntitlement(t, r, testBEName)
		if be.Annotations[ContractStopAtAnnotation] != "2027-03-18T00:00:00Z" {
			t.Errorf("annotations = %v", be.Annotations)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonContractStopScheduled)
		if !hasEvent(stopEvents(rec), EventReasonContractStopScheduled) {
			t.Error("no ContractStopScheduled event")
		}
		if want := untilJustAfter(testStop, now); res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %s, want just after the stop (%s)", res.RequeueAfter, want)
		}
	})

	t.Run("a stop undone before it's made continues the subscription", func(t *testing.T) {
		be := stoppingEntitlement()
		be.Spec.Contract.Term = &billingv1alpha1.ContractTerm{Months: 12, AtEnd: billingv1alpha1.ContractTermAtEndMonthToMonth}
		be.Annotations[ContractStopAtAnnotation] = "2027-03-18T00:00:00Z"
		r, omc, rec := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return testStop.AddDate(0, 0, -10) }

		reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 0 || len(omc.ensureCalls) != 1 {
			t.Fatalf("calls = %v, want the subscription converged (which continues it)", omc.calls)
		}
		got, _ := getEntitlement(t, r, testBEName)
		if _, ok := got.Annotations[ContractStopAtAnnotation]; ok {
			t.Errorf("annotations = %v, want the stop forgotten", got.Annotations)
		}
		if !hasEvent(stopEvents(rec), EventReasonContractStopUndone) {
			t.Error("no ContractStopUndone event")
		}
	})

	t.Run("at the stop it subscribes to offerAfterRef on the invoice day", func(t *testing.T) {
		r, omc, rec := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		now := testStop.Add(10 * time.Second)
		r.Now = func() time.Time { return now }
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusInactive, Plan: &om.PlanReference{Key: "test_uid"}}}
		omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
			return openmeter.SubscriptionState{Current: om.Subscription{Id: "sub-2", ActiveFrom: testStop, Plan: &om.PlanReference{Key: d.PlanKey}}, Changed: true}, nil
		}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 1 {
			t.Fatalf("calls = %v", omc.calls)
		}
		d := omc.ensureCalls[0]
		if d.PlanKey != "payg_uid" || d.ChangeAtPeriodEnd || d.MoveAnchor ||
			d.StartsAt == nil || !d.StartsAt.Equal(testStop) || d.BillingAnchor == nil || d.BillingAnchor.Day() != 1 {
			t.Errorf("desired = %+v, want payg from the stop, billed on the 1st", d)
		}
		be, _ := getEntitlement(t, r, testBEName)
		if be.Annotations[ContractStoppedAtAnnotation] != "2027-03-18T00:00:00Z" {
			t.Errorf("annotations = %v", be.Annotations)
		}
		events := stopEvents(rec)
		if !hasEvent(events, EventReasonContractStopped) || hasEvent(events, EventReasonContractStoppedLate) {
			t.Errorf("events = %v, want ContractStopped only", events)
		}

		// Afterwards it's an account without a contract, on offerAfterRef
		// until billing moves offerRef there.
		omc.ensureFn = nil
		reconcileEntitlement(t, r, testBEName)
		if d := omc.ensureCalls[1]; d.PlanKey != "payg_uid" || d.StartsAt != nil || d.ChangeAtPeriodEnd || d.BillingAnchor.Day() != 1 {
			t.Errorf("after the stop, desired = %+v", d)
		}
	})

	t.Run("a contract still charging after the stop is canceled and reported", func(t *testing.T) {
		r, omc, rec := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		r.Now = func() time.Time { return testStop.Add(48 * time.Hour) }
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusActive, Plan: &om.PlanReference{Key: "test_uid"}}}

		reconcileEntitlement(t, r, testBEName)

		if !slices.Contains(omc.calls, "CancelSubscriptions "+testAccountUID) || len(omc.ensureCalls) != 1 {
			t.Fatalf("calls = %v, want the contract canceled and payg subscribed", omc.calls)
		}
		events := stopEvents(rec)
		late := 0
		for _, e := range events {
			if strings.Contains(e, EventReasonContractStoppedLate) {
				late++
			}
		}
		if late != 1 {
			t.Errorf("events = %v, want one ContractStoppedLate", events)
		}
	})

	t.Run("a contract stops charging while the Offer it moves onto isn't ready, and moves once it is", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			before *billingv1alpha1.Offer // payg at the stop, nil when it's missing
			reason string
		}{
			{name: "missing", reason: conditionReasonOfferNotFound},
			{name: "not GA", before: func() *billingv1alpha1.Offer {
				o := paygOffer()
				o.Spec.LaunchStage = billingv1alpha1.OfferLaunchStageDraft
				return o
			}(), reason: conditionReasonOfferNotAssignable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				objs := []client.Object{stoppingEntitlement(), payingAccount(), cpuOffer()}
				if tc.before != nil {
					objs = append(objs, tc.before)
				}
				r, base, rec := newEntitlementReconciler(t, objs...)
				omc := &stopFake{fakeSubscriptionClient: base}
				r.OpenMeterClient = omc
				// The provider comes back two days after the stop to find the
				// contract still charging.
				now := testStop.Add(48 * time.Hour)
				r.Now = func() time.Time { return now }
				canceledAt := now
				omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusActive, Plan: &om.PlanReference{Key: "test_uid"},
					Metadata: &om.Metadata{subscriptionMetadataOffer: "test-offer"}}}

				reconcileEntitlement(t, r, testBEName)

				if !slices.Contains(omc.calls, "CancelSubscriptions "+testAccountUID) {
					t.Fatalf("calls = %v, want the contract canceled on the first reconcile", omc.calls)
				}
				if len(omc.ensureCalls) != 0 {
					t.Fatalf("subscribed %v before payg was ready", omc.ensureCalls)
				}
				assertCondition(t, r, metav1.ConditionFalse, tc.reason)
				if events := stopEvents(rec); !hasEvent(events, EventReasonContractStoppedLate) {
					t.Errorf("events = %v, want ContractStoppedLate for the late cancel", events)
				}
				be, _ := getEntitlement(t, r, testBEName)
				if _, ok := be.Annotations[ContractStoppedAtAnnotation]; ok {
					t.Error("recorded as stopped before the account was subscribed")
				}

				// payg is ready a day later, which wakes the entitlement.
				omc.calls = nil
				omc.subs[0].Status = om.SubscriptionStatusInactive
				omc.subs[0].ActiveTo = &canceledAt
				now = now.Add(24 * time.Hour)
				ready := paygOffer()
				if tc.before == nil {
					if err := r.Create(context.Background(), ready); err != nil {
						t.Fatal(err)
					}
				} else {
					var current billingv1alpha1.Offer
					if err := r.Get(context.Background(), types.NamespacedName{Name: "payg"}, &current); err != nil {
						t.Fatal(err)
					}
					current.Spec = ready.Spec
					if err := r.Update(context.Background(), &current); err != nil {
						t.Fatal(err)
					}
				}
				if reqs := r.entitlementsForOffer(context.Background(), ready); len(reqs) != 1 || reqs[0].Name != testBEName {
					t.Fatalf("payg changing enqueues %v, want the stopping entitlement", reqs)
				}
				omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
					return openmeter.SubscriptionState{Current: om.Subscription{Id: "sub-2", ActiveFrom: now, Plan: &om.PlanReference{Key: d.PlanKey}}, Changed: true}, nil
				}

				reconcileEntitlement(t, r, testBEName)

				if slices.Contains(omc.calls, "CancelSubscriptions "+testAccountUID) {
					t.Errorf("calls = %v, want the ended contract left alone", omc.calls)
				}
				if len(omc.ensureCalls) != 1 || omc.ensureCalls[0].PlanKey != "payg_uid" {
					t.Fatalf("ensure calls = %v, want payg", omc.ensureCalls)
				}
				be, _ = getEntitlement(t, r, testBEName)
				if be.Annotations[ContractStoppedAtAnnotation] != "2027-03-18T00:00:00Z" {
					t.Errorf("annotations = %v", be.Annotations)
				}
				events := stopEvents(rec)
				if !hasEvent(events, EventReasonContractStopped) {
					t.Errorf("events = %v, want ContractStopped", events)
				}
				// The day between the cancel and payg is the unbilled gap, not
				// the two days the contract charged for after its stop.
				for _, e := range events {
					if strings.Contains(e, EventReasonContractStoppedLate) && !strings.Contains(e, "24h0m0s after the contract's subscription ended") {
						t.Errorf("late event = %q, want the gap from the cancel", e)
					}
				}
			})
		}
	})

	t.Run("a late start leaves a gap, which is reported", func(t *testing.T) {
		r, omc, rec := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		now := testStop.Add(time.Hour)
		r.Now = func() time.Time { return now }
		omc.ensureFn = func(d openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
			return openmeter.SubscriptionState{Current: om.Subscription{Id: "sub-2", ActiveFrom: now, Plan: &om.PlanReference{Key: d.PlanKey}}, Changed: true}, nil
		}

		reconcileEntitlement(t, r, testBEName)

		if events := stopEvents(rec); !hasEvent(events, EventReasonContractStoppedLate) {
			t.Errorf("events = %v, want ContractStoppedLate for the gap", events)
		}
	})

	t.Run("an account that can't pay waits", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, stoppingEntitlement(), testAccount())
		r.Now = func() time.Time { return testStop.Add(time.Minute) }
		omc.ensureFn = func(openmeter.DesiredSubscription) (openmeter.SubscriptionState, error) {
			return openmeter.SubscriptionState{}, errors.Join(openmeter.ErrCustomerBillingNotReady)
		}

		reconcileEntitlement(t, r, testBEName)

		assertCondition(t, r, metav1.ConditionFalse, conditionReasonContractStopping)
		be, _ := getEntitlement(t, r, testBEName)
		if _, ok := be.Annotations[ContractStoppedAtAnnotation]; ok {
			t.Error("recorded as stopped before the account was subscribed")
		}
	})

	t.Run("once billing moves offerRef, offerRef is followed", func(t *testing.T) {
		be := stoppingEntitlement()
		be.Spec.OfferRef.Name = "test-offer" // staff picked another Offer after the stop
		be.Annotations[ContractStoppedAtAnnotation] = "2027-03-18T00:00:00Z"
		be.Annotations[billingv1alpha1.BillingEntitlementContractStoppedAtAnnotation] = "2027-03-18T00:00:00Z"
		r, omc, _ := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return testStop.AddDate(0, 2, 0) }

		reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 1 || omc.ensureCalls[0].PlanKey != "test_uid" || omc.ensureCalls[0].ChangeAtPeriodEnd {
			t.Errorf("calls = %v, want an immediate move onto offerRef", omc.ensureCalls)
		}
	})
}
