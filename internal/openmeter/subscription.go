// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// The provider no longer subscribes customers to plans: billing builds
// every invoice, and OpenMeter only meters usage. Subscriptions made before
// are still read, to tell billing whether OpenMeter ever invoiced an
// account, and canceled if one is still running.

// subscriptionListPageSize is the page size used when listing a customer's
// subscriptions.
const subscriptionListPageSize = 100

// CancelSubscriptions ends every live subscription of the customer now:
// scheduled ones are deleted, active ones canceled immediately, and canceled
// ones (ending in the future) continued and then canceled immediately — a
// canceled subscription cannot be canceled again. A missing customer is
// treated as success.
func (c *client) CancelSubscriptions(ctx context.Context, customerKey CustomerKey) error {
	if customerKey == "" {
		return &PermanentError{Err: errors.New("customerKey is required")}
	}
	subs, err := c.ListSubscriptions(ctx, customerKey)
	if errors.Is(err, ErrCustomerNotFound) {
		return nil
	}
	if err != nil {
		return err
	}

	// Scheduled successors first: continuing a canceled subscription fails
	// while one is scheduled after it.
	for _, s := range subs {
		if s.Status != om.SubscriptionStatusScheduled {
			continue
		}
		rsp, err := c.api.DeleteSubscriptionWithResponse(ctx, s.Id)
		if err != nil {
			return classify(nil, nil, err)
		}
		if rsp.StatusCode() != http.StatusNotFound {
			if err := classifySubscription(rsp.HTTPResponse, rsp.Body); err != nil {
				return fmt.Errorf("delete scheduled subscription %s: %w", s.Id, err)
			}
		}
	}

	var immediate om.SubscriptionTiming
	if err := immediate.FromSubscriptionTimingEnum(om.SubscriptionTimingEnumImmediate); err != nil {
		return &PermanentError{Err: err}
	}
	for _, s := range subs {
		switch s.Status {
		case om.SubscriptionStatusCanceled:
			rsp, err := c.api.UnscheduleCancelationWithResponse(ctx, s.Id)
			if err != nil {
				return classify(nil, nil, err)
			}
			if err := classifySubscription(rsp.HTTPResponse, rsp.Body); err != nil {
				return fmt.Errorf("continue subscription %s before canceling: %w", s.Id, err)
			}
		case om.SubscriptionStatusActive:
		default:
			continue
		}
		rsp, err := c.api.CancelSubscriptionWithResponse(ctx, s.Id, om.CancelSubscriptionJSONRequestBody{Timing: &immediate})
		if err != nil {
			return classify(nil, nil, err)
		}
		if err := classifySubscription(rsp.HTTPResponse, rsp.Body); err != nil {
			return fmt.Errorf("cancel subscription %s: %w", s.Id, err)
		}
	}
	return nil
}

// ListSubscriptions returns every subscription of the customer, live or
// ended, newest first. Returns ErrCustomerNotFound when the customer does not
// exist.
func (c *client) ListSubscriptions(ctx context.Context, customerKey CustomerKey) ([]om.Subscription, error) {
	var all []om.Subscription
	pageSize := om.PaginationPageSize(subscriptionListPageSize)
	for page := 1; ; page++ {
		pp := om.PaginationPage(page)
		rsp, err := c.api.ListCustomerSubscriptionsWithResponse(ctx, string(customerKey), &om.ListCustomerSubscriptionsParams{
			Page:     &pp,
			PageSize: &pageSize,
		})
		if err != nil {
			return nil, classify(nil, nil, err)
		}
		if rsp.StatusCode() == http.StatusNotFound {
			return nil, ErrCustomerNotFound
		}
		if err := classify(rsp.HTTPResponse, rsp.Body, nil); err != nil {
			return nil, err
		}
		if rsp.JSON200 == nil {
			return nil, &TransientError{Err: errors.New("unexpected empty 200 response from ListCustomerSubscriptions")}
		}
		all = append(all, rsp.JSON200.Items...)
		if len(rsp.JSON200.Items) == 0 || page*subscriptionListPageSize >= rsp.JSON200.TotalCount {
			return all, nil
		}
	}
}

// classifySubscription classifies a subscription endpoint response. OpenMeter
// answers 403 for a lifecycle transition the subscription's current state
// does not allow (e.g. canceling a canceled subscription), not for
// authentication, so that is reported as transient: the caller re-reads the
// state and decides again.
func classifySubscription(resp *http.Response, body []byte) error {
	err := classify(resp, body, nil)
	var perm *PermanentError
	if errors.As(err, &perm) && perm.StatusCode == http.StatusForbidden {
		return &TransientError{
			Err:        fmt.Errorf("openmeter refused the subscription transition in its current state: %s", perm.ResponseBody),
			StatusCode: perm.StatusCode,
		}
	}
	return err
}
