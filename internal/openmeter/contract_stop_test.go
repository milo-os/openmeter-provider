// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	omv3 "github.com/openmeterio/openmeter/api/v3"
)

func TestScheduleContractStop(t *testing.T) {
	stop := time.Date(2027, time.March, 18, 0, 0, 0, 0, time.UTC)
	setup := func(t *testing.T, periodEnd time.Time) (Client, *fakeServer, string) {
		t.Helper()
		c, f := newTestClient(t)
		f.seedCustomer("cust")
		f.seedPlanVersion("p", 1, omv3.BillingPlanStatusActive)
		state, err := c.EnsureSubscription(context.Background(), desiredSub("p"))
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		id := state.Current.Id
		f.billingPeriods[id] = om.Period{From: periodEnd.AddDate(0, -1, 0), To: periodEnd}
		return c, f, id
	}

	t.Run("before the last month, nothing yet", func(t *testing.T) {
		c, f, _ := setup(t, stop.AddDate(0, -1, 0))
		res, err := c.ScheduleContractStop(context.Background(), "cust", stop)
		if err != nil {
			t.Fatalf("ScheduleContractStop: %v", err)
		}
		if res.Scheduled || res.AlreadyScheduled || res.NextCheck == nil || !res.NextCheck.Equal(stop.AddDate(0, -1, 0)) {
			t.Errorf("result = %+v, want nothing and a check at the period's end", res)
		}
		if got := f.subsByStatus("cust"); !equalStrings(got, []string{"active:p@1"}) {
			t.Errorf("subscriptions = %v", got)
		}
	})

	t.Run("in the last month, canceled at the stop, once", func(t *testing.T) {
		c, f, id := setup(t, stop)
		res, err := c.ScheduleContractStop(context.Background(), "cust", stop)
		if err != nil {
			t.Fatalf("ScheduleContractStop: %v", err)
		}
		sub := f.subscriptions[id]
		if !res.Scheduled || sub.Status != om.SubscriptionStatusCanceled || sub.ActiveTo == nil || !sub.ActiveTo.Equal(stop) {
			t.Fatalf("result = %+v, subscription = %s until %v", res, sub.Status, sub.ActiveTo)
		}
		writes := f.subscriptionWrites
		res, err = c.ScheduleContractStop(context.Background(), "cust", stop)
		if err != nil || !res.AlreadyScheduled || f.subscriptionWrites != writes {
			t.Errorf("again: result = %+v, err = %v, writes %d -> %d", res, err, writes, f.subscriptionWrites)
		}
	})

	t.Run("canceled at another time in the last month, canceled again at the stop", func(t *testing.T) {
		c, f, id := setup(t, stop)
		sub := f.subscriptions[id]
		other := stop.AddDate(0, 0, -3)
		sub.Status, sub.ActiveTo = om.SubscriptionStatusCanceled, &other
		f.subscriptions[id] = sub
		res, err := c.ScheduleContractStop(context.Background(), "cust", stop)
		if err != nil {
			t.Fatalf("ScheduleContractStop: %v", err)
		}
		if got := f.subscriptions[id]; !res.Scheduled || got.ActiveTo == nil || !got.ActiveTo.Equal(stop) {
			t.Errorf("result = %+v, subscription ends %v, want %s", res, got.ActiveTo, stop)
		}
	})

	t.Run("nothing subscribed, nothing to do", func(t *testing.T) {
		c, f := newTestClient(t)
		f.seedCustomer("cust")
		res, err := c.ScheduleContractStop(context.Background(), "cust", stop)
		if err != nil || res.Subscription != nil || res.Scheduled {
			t.Errorf("result = %+v, err = %v", res, err)
		}
	})
}
