// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"errors"
	"fmt"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// ContractStopSchedule is what ScheduleContractStop found or did.
type ContractStopSchedule struct {
	// Subscription is the customer's live subscription, when it has one.
	Subscription *om.Subscription
	// Scheduled reports that the cancel at the stop was just sent.
	Scheduled bool
	// AlreadyScheduled reports that the subscription was already canceled
	// at the stop.
	AlreadyScheduled bool
	// NextCheck, when set, is when to try again: the end of the current
	// billing period, which isn't the stop, so the stop is still more than a
	// period away.
	NextCheck *time.Time
}

// ScheduleContractStop cancels the customer's subscription at stop, a
// contract's stop date, once its current billing period ends there: the
// contract's last month. OpenMeter then stops charging at the stop by
// itself, and charges nothing in advance for the period after, even if the
// provider is down then. Earlier, it does nothing and reports when the
// current period ends. A subscription already canceled at stop is left
// alone; one canceled at another time in the last month is continued and
// canceled again at stop.
//
// It never restores a canceled subscription outside the last month: the
// caller converges the subscription as usual then (EnsureSubscription
// restores it), which also undoes a cancel scheduled for a stop that moved.
func (c *client) ScheduleContractStop(ctx context.Context, customerKey CustomerKey, stop time.Time) (ContractStopSchedule, error) {
	var result ContractStopSchedule
	subs, err := c.ListSubscriptions(ctx, customerKey)
	if errors.Is(err, ErrCustomerNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	live := LiveSubscription(subs)
	if live == nil {
		return result, nil
	}
	result.Subscription = live
	if live.Status == om.SubscriptionStatusCanceled && live.ActiveTo != nil && live.ActiveTo.Equal(stop) {
		result.AlreadyScheduled = true
		return result, nil
	}
	period, err := c.currentBillingPeriod(ctx, live.Id)
	if err != nil {
		return result, fmt.Errorf("get billing period: %w", err)
	}
	if period == nil || !period.To.Equal(stop) {
		if period != nil && period.To.Before(stop) {
			next := period.To
			result.NextCheck = &next
		}
		return result, nil
	}
	if live.Status == om.SubscriptionStatusCanceled {
		rsp, err := c.api.UnscheduleCancelationWithResponse(ctx, live.Id)
		if err != nil {
			return result, classify(nil, nil, err)
		}
		if err := classifySubscription(rsp.HTTPResponse, rsp.Body); err != nil {
			return result, fmt.Errorf("continue subscription %s before canceling it at the contract's stop: %w", live.Id, err)
		}
	}
	var at om.SubscriptionTiming
	if err := at.FromSubscriptionTiming1(stop); err != nil {
		return result, &PermanentError{Err: err}
	}
	rsp, err := c.api.CancelSubscriptionWithResponse(ctx, live.Id, om.CancelSubscriptionJSONRequestBody{Timing: &at})
	if err != nil {
		return result, classify(nil, nil, err)
	}
	if err := classifySubscription(rsp.HTTPResponse, rsp.Body); err != nil {
		return result, fmt.Errorf("cancel subscription %s at the contract's stop %s: %w", live.Id, stop.UTC().Format(time.RFC3339), err)
	}
	result.Scheduled = true
	return result, nil
}

// LiveSubscription is the customer's subscription that bills it now:
// active, or canceled and ending later. subs is newest first, as
// ListSubscriptions returns them.
func LiveSubscription(subs []om.Subscription) *om.Subscription {
	for i := range subs {
		if subs[i].Status == om.SubscriptionStatusActive || subs[i].Status == om.SubscriptionStatusCanceled {
			return &subs[i]
		}
	}
	return nil
}
