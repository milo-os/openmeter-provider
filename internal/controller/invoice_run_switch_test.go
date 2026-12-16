// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

var testSwitchDate = time.Date(2027, time.January, 15, 0, 0, 0, 0, time.UTC)

// switchedEntitlement is on test-offer, switched to billing from 15
// January 2027.
func switchedEntitlement() *billingv1alpha1.BillingEntitlement {
	be := testEntitlement(testBEName, "test-offer")
	be.Annotations = map[string]string{InvoiceRunSwitchDateAnnotation: "2027-01-15"}
	return be
}

func TestBillingEntitlement_InvoiceRunSwitch(t *testing.T) {
	t.Run("before the switch date it cancels there and changes nothing else", func(t *testing.T) {
		r, omc, rec := newStopReconciler(t, switchedEntitlement(), payingAccount())
		now := testSwitchDate.AddDate(0, 0, -5)
		r.Now = func() time.Time { return now }
		omc.schedule = openmeter.ContractStopSchedule{Scheduled: true, Subscription: &om.Subscription{Id: "sub-1"}}

		res := reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 1 || !omc.scheduled[0].Equal(testSwitchDate) {
			t.Fatalf("scheduled = %v, want the switch date", omc.scheduled)
		}
		if len(omc.ensureCalls) != 0 || len(omc.endCalls) != 0 {
			t.Errorf("calls = %v, want nothing but the cancel", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonSwitchScheduled)
		if !hasEvent(stopEvents(rec), EventReasonSwitchScheduled) {
			t.Error("no InvoiceRunSwitchScheduled event")
		}
		if want := untilJustAfter(testSwitchDate, now); res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %s, want just after the switch date (%s)", res.RequeueAfter, want)
		}
	})

	t.Run("a contract set to stop is left to billing", func(t *testing.T) {
		be := stoppingEntitlement()
		be.Annotations[InvoiceRunSwitchDateAnnotation] = "2027-01-15"
		r, omc, _ := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 0, -5) }
		omc.schedule = openmeter.ContractStopSchedule{AlreadyScheduled: true, Subscription: &om.Subscription{Id: "sub-1"}}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 1 || !omc.scheduled[0].Equal(testSwitchDate) {
			t.Fatalf("scheduled = %v, want only the switch date, not the contract's stop", omc.scheduled)
		}
		got, _ := getEntitlement(t, r, testBEName)
		if _, ok := got.Annotations[ContractStopAtAnnotation]; ok {
			t.Errorf("annotations = %v, want no contract stop recorded", got.Annotations)
		}
	})

	t.Run("a period ending before the switch date waits for the one ending there", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		now := testSwitchDate.AddDate(0, 0, -40)
		r.Now = func() time.Time { return now }
		next := testSwitchDate.AddDate(0, -1, 0)
		omc.schedule = openmeter.ContractStopSchedule{Subscription: &om.Subscription{Id: "sub-1"}, NextCheck: &next}

		res := reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 0 {
			t.Errorf("calls = %v, want the subscription left alone", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonSwitchWaiting)
		if want := untilJustAfter(next, now); res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %s, want just after the period ends (%s)", res.RequeueAfter, want)
		}
	})

	t.Run("a billing period that doesn't end on the switch date is reported", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 0, -5) }
		omc.schedule = openmeter.ContractStopSchedule{Subscription: &om.Subscription{Id: "sub-1"}}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 0 {
			t.Errorf("calls = %v, want the subscription left alone", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchNotBillingDay)
	})

	t.Run("after the switch date it never subscribes again", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		r.Now = func() time.Time { return testSwitchDate.Add(time.Hour) }

		res := reconcileEntitlement(t, r, testBEName)

		if len(omc.calls) != 1 || omc.calls[0] != "ListSubscriptions" {
			t.Errorf("calls = %v, want only a check that nothing runs past the switch date", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonInvoicedByBilling)
		if res.RequeueAfter != 0 {
			t.Errorf("RequeueAfter = %s, want nothing to come back for", res.RequeueAfter)
		}
	})

	t.Run("after the switch date a subscription still running is stopped and reported", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 0, 3) }
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusActive}}
		periodEnd := testSwitchDate.AddDate(0, 1, 0)
		omc.schedule = openmeter.ContractStopSchedule{Subscription: &omc.subs[0], NextCheck: &periodEnd}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 2 || !omc.scheduled[1].Equal(periodEnd) {
			t.Errorf("scheduled = %v, want a cancel at the end of the current period, %s", omc.scheduled, periodEnd)
		}
		if len(omc.ensureCalls) != 0 {
			t.Errorf("calls = %v, want the subscription never converged", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchMissed)
	})

	t.Run("a subscription that ran past the switch date and ended keeps the account held", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 1, 1) }
		// Canceled late, at the end of the period after the switch date.
		ended := testSwitchDate.AddDate(0, 1, 0)
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusInactive, ActiveTo: &ended}}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 0 {
			t.Errorf("scheduled = %v, want nothing: it has ended", omc.scheduled)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchMissed)
	})

	t.Run("once staff credit the overlap, the account is released", func(t *testing.T) {
		be := switchedEntitlement()
		be.Annotations[InvoiceRunOverlapCreditedAnnotation] = "credit note CN-1"
		r, omc, _ := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 1, 1) }
		ended := testSwitchDate.AddDate(0, 1, 0)
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusInactive, ActiveTo: &ended}}

		reconcileEntitlement(t, r, testBEName)

		assertCondition(t, r, metav1.ConditionTrue, conditionReasonInvoicedByBilling)
	})

	t.Run("a credit marked while the subscription still runs doesn't release it", func(t *testing.T) {
		be := switchedEntitlement()
		be.Annotations[InvoiceRunOverlapCreditedAnnotation] = "too early"
		r, omc, _ := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return testSwitchDate.AddDate(0, 0, 3) }
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusActive}}
		periodEnd := testSwitchDate.AddDate(0, 1, 0)
		omc.schedule = openmeter.ContractStopSchedule{Subscription: &omc.subs[0], NextCheck: &periodEnd}

		reconcileEntitlement(t, r, testBEName)

		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchMissed)
		got, _ := getEntitlement(t, r, testBEName)
		if _, ok := got.Annotations[InvoiceRunOverlapCreditedAnnotation]; ok {
			t.Fatal("kept a credit mark set while the subscription still runs")
		}

		// It ends a month after the switch date, with its last invoice: the
		// early mark is gone, so the account stays held.
		ended := testSwitchDate.AddDate(0, 1, 0)
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusInactive, ActiveTo: &ended}}
		r.Now = func() time.Time { return ended.Add(time.Hour) }
		reconcileEntitlement(t, r, testBEName)
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchMissed)
	})

	t.Run("after the switch date a subscription that ended on it is fine", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, switchedEntitlement(), payingAccount())
		r.Now = func() time.Time { return testSwitchDate.Add(time.Minute) }
		// Still canceled, not yet inactive, ending on the switch date.
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusCanceled, ActiveTo: &testSwitchDate}}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.scheduled) != 0 {
			t.Errorf("scheduled = %v, want nothing", omc.scheduled)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonInvoicedByBilling)
	})

	t.Run("an unreadable switch date leaves the subscription alone", func(t *testing.T) {
		be := switchedEntitlement()
		be.Annotations[InvoiceRunSwitchDateAnnotation] = "15 January"
		r, omc, _ := newStopReconciler(t, be, payingAccount())

		reconcileEntitlement(t, r, testBEName)

		if len(omc.calls) != 0 {
			t.Errorf("calls = %v, want none", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchNotBillingDay)
	})
}

// Where billing invoices new accounts, one that has never had a subscription
// never gets one, and one that has is converged as before.
func TestBillingEntitlement_BillingInvoicesNewAccounts(t *testing.T) {
	now := testSwitchDate
	ended, later := now.Add(-time.Hour), now.AddDate(0, 1, 0)
	for name, tc := range map[string]struct {
		subs       []om.Subscription
		err        error
		openMeter  bool
		subscribes bool
	}{
		"no subscription":               {},
		"no customer yet":               {err: openmeter.ErrCustomerNotFound},
		"one that has ended":            {subs: []om.Subscription{{Id: "sub-1", ActiveTo: &ended}}, subscribes: true},
		"a running one":                 {subs: []om.Subscription{{Id: "sub-1"}}, subscribes: true},
		"one ending later":              {subs: []om.Subscription{{Id: "sub-1", ActiveTo: &later}}, subscribes: true},
		"where OpenMeter invoices them": {openMeter: true, subscribes: true},
	} {
		t.Run(name, func(t *testing.T) {
			r, omc, _ := newStopReconciler(t, testEntitlement(testBEName, "test-offer"), payingAccount())
			r.Now = func() time.Time { return now }
			r.BillingInvoicesNewAccounts = !tc.openMeter
			omc.subs, omc.listErr = tc.subs, tc.err

			reconcileEntitlement(t, r, testBEName)

			if got := len(omc.ensureCalls) > 0; got != tc.subscribes {
				t.Fatalf("calls = %v, want a subscription ensured: %v", omc.calls, tc.subscribes)
			}
			if !tc.subscribes {
				assertCondition(t, r, metav1.ConditionTrue, conditionReasonNeverSubscribed)
			}
		})
	}

	t.Run("a stopped contract moves onto the offer it stops to", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, stoppingEntitlement(), payingAccount())
		r.Now = func() time.Time { return testStop.Add(time.Hour) }
		r.BillingInvoicesNewAccounts = true
		be, _ := getEntitlement(t, r, testBEName)
		be.Annotations[ContractStopAtAnnotation] = testStop.Format(time.RFC3339)
		if err := r.Update(context.Background(), be); err != nil {
			t.Fatal(err)
		}
		stopped := testStop
		omc.subs = []om.Subscription{{Id: "sub-1", ActiveTo: &stopped}}

		reconcileEntitlement(t, r, testBEName)

		if len(omc.ensureCalls) != 1 || omc.ensureCalls[0].PlanKey != planKeyForOffer(paygOffer()) {
			t.Fatalf("calls = %v, want it subscribed to payg", omc.calls)
		}
	})

	t.Run("not knowing isn't having none", func(t *testing.T) {
		r, omc, _ := newStopReconciler(t, testEntitlement(testBEName, "test-offer"), payingAccount())
		r.BillingInvoicesNewAccounts = true
		omc.listErr = errors.New("OpenMeter is down")
		if _, err := reconcileEntitlementErr(r, testBEName); err == nil {
			t.Fatal("no error, so it isn't tried again")
		}
		if len(omc.ensureCalls) != 0 {
			t.Errorf("calls = %v, want no subscription", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonOpenMeterError)
	})
}

// TestBillingEntitlement_EndOnSwitchDate: an account split on a day that
// isn't an OpenMeter billing day, because staff asked for it.
func TestBillingEntitlement_EndOnSwitchDate(t *testing.T) {
	setup := func(t *testing.T, now time.Time) (*BillingEntitlementReconciler, *stopFake) {
		t.Helper()
		be := switchedEntitlement()
		be.Annotations[EndOnSwitchDateAnnotation] = "true"
		r, omc, _ := newStopReconciler(t, be, payingAccount())
		r.Now = func() time.Time { return now }
		omc.schedule = openmeter.ContractStopSchedule{Subscription: &om.Subscription{Id: "sub-1"}}
		return r, omc
	}
	cancel := "CancelSubscriptions " + testAccountUID

	t.Run("it waits for the last minutes before", func(t *testing.T) {
		now := testSwitchDate.Add(-5 * time.Hour)
		r, omc := setup(t, now)

		res := reconcileEntitlement(t, r, testBEName)

		if slices.Contains(omc.calls, cancel) {
			t.Errorf("calls = %v, want the subscription left running", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonSwitchWaiting)
		if want := untilJustAfter(testSwitchDate.Add(-endBeforeSwitch), now); res.RequeueAfter != want {
			t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
		}
	})

	t.Run("it ends before the switch date, so no usage is billed twice", func(t *testing.T) {
		now := testSwitchDate.Add(-10 * time.Minute)
		r, omc := setup(t, now)

		reconcileEntitlement(t, r, testBEName)

		if !slices.Contains(omc.calls, cancel) {
			t.Fatalf("calls = %v, want the subscription ended", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonInvoicedByBilling)

		// Past the switch date, nothing ran past it.
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusInactive, ActiveTo: &now}}
		r.Now = func() time.Time { return testSwitchDate.Add(time.Minute) }
		reconcileEntitlement(t, r, testBEName)
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonInvoicedByBilling)
	})

	t.Run("billing isn't told until it has ended", func(t *testing.T) {
		r, omc := setup(t, testSwitchDate.Add(-10*time.Minute))
		omc.cancelFn = func(openmeter.CustomerKey) error { return errors.New("unavailable") }

		_, _ = reconcileEntitlementErr(r, testBEName)

		if c := subscriptionCondition(t, r); c != nil && c.Reason == conditionReasonInvoicedByBilling {
			t.Errorf("condition = %s, want it not reported as ended", c.Reason)
		}
	})

	t.Run("one still running past the switch date holds the invoices", func(t *testing.T) {
		r, omc := setup(t, testSwitchDate.Add(time.Hour))
		omc.subs = []om.Subscription{{Id: "sub-1", Status: om.SubscriptionStatusActive}}

		reconcileEntitlement(t, r, testBEName)

		if slices.Contains(omc.calls, cancel) {
			t.Errorf("calls = %v, want no cancel partway through a day billing bills", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionFalse, conditionReasonSwitchMissed)
	})

	t.Run("a billing day is canceled there as usual", func(t *testing.T) {
		r, omc := setup(t, testSwitchDate.Add(-10*time.Minute))
		omc.schedule.AlreadyScheduled = true

		reconcileEntitlement(t, r, testBEName)

		if slices.Contains(omc.calls, cancel) {
			t.Errorf("calls = %v, want the scheduled cancel left", omc.calls)
		}
		assertCondition(t, r, metav1.ConditionTrue, conditionReasonSwitchScheduled)
	})
}
