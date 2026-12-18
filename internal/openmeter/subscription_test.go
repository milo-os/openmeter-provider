// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// serveSubscriptions emulates OpenMeter's subscription lifecycle closely
// enough to exercise ListSubscriptions and CancelSubscriptions:
//
//   - transitions not allowed in the current state are 403 (cancel only
//     from active, continue only from canceled, delete only when
//     scheduled);
//   - an immediate cancel ends the subscription now;
//   - continuing a canceled subscription fails while one is scheduled
//     after it.
//
// Statuses are stored, not computed from time.
func (f *fakeServer) serveSubscriptions(w http.ResponseWriter, r *http.Request) bool {
	writeJSON := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	problem := func(status int, detail string) {
		writeJSON(status, map[string]any{"status": status, "detail": detail})
	}

	if strings.HasPrefix(r.URL.Path, "/api/v1/customers/") && strings.HasSuffix(r.URL.Path, "/subscriptions") {
		key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/customers/"), "/subscriptions")
		cust, ok := f.customers[key]
		if !ok {
			problem(http.StatusNotFound, "customer not found")
			return true
		}
		subs := f.customerSubscriptions(cust.Id)
		page, pageSize := pageParams(r)
		start, end := pageBounds(page, pageSize, len(subs))
		writeJSON(http.StatusOK, om.SubscriptionPaginatedResponse{
			Items: subs[start:end], Page: page, PageSize: pageSize, TotalCount: len(subs),
		})
		return true
	}

	if !strings.HasPrefix(r.URL.Path, "/api/v1/subscriptions/") {
		return false
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/subscriptions"), "/"), "/")
	sub, ok := f.subscriptions[parts[0]]
	if !ok {
		problem(http.StatusNotFound, "subscription not found")
		return true
	}
	forbidden := func() {
		problem(http.StatusForbidden, fmt.Sprintf("transition not allowed in state %s", sub.Status))
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case r.Method == http.MethodDelete && action == "":
		if sub.Status != om.SubscriptionStatusScheduled {
			forbidden()
			return true
		}
		delete(f.subscriptions, sub.Id)
		f.subscriptionWrites++
		w.WriteHeader(http.StatusNoContent)

	case action == "cancel":
		if sub.Status != om.SubscriptionStatusActive {
			forbidden()
			return true
		}
		f.subscriptionWrites++
		end := f.now()
		sub.Status = om.SubscriptionStatusInactive
		sub.ActiveTo = &end
		f.subscriptions[sub.Id] = sub
		writeJSON(http.StatusOK, sub)

	case action == "unschedule-cancelation":
		if sub.Status != om.SubscriptionStatusCanceled {
			forbidden()
			return true
		}
		for _, other := range f.subscriptions {
			if other.CustomerId == sub.CustomerId && other.Status == om.SubscriptionStatusScheduled {
				problem(http.StatusConflict, "only_single_subscription_allowed_per_customer_at_a_time")
				return true
			}
		}
		f.subscriptionWrites++
		sub.Status = om.SubscriptionStatusActive
		sub.ActiveTo = nil
		f.subscriptions[sub.Id] = sub
		writeJSON(http.StatusOK, sub)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
	return true
}

// seedSubscription stores a subscription of the customer keyed key on plan,
// with the given status.
func (f *fakeServer) seedSubscription(key, plan string, status om.SubscriptionStatus) om.Subscription {
	f.subscriptionSeq++
	sub := om.Subscription{
		Id:         fmt.Sprintf("sub-%d", f.subscriptionSeq),
		CustomerId: "id-" + key,
		Name:       plan,
		Plan:       &om.PlanReference{Id: "plan-" + plan, Key: plan, Version: 1},
		Status:     status,
		// The sequence breaks ties between subscriptions created in the
		// same instant, keeping the newest-first order deterministic.
		ActiveFrom: f.now().Add(time.Duration(f.subscriptionSeq) * time.Millisecond),
	}
	if status == om.SubscriptionStatusCanceled {
		end := f.now().Add(30 * 24 * time.Hour)
		sub.ActiveTo = &end
	}
	f.subscriptions[sub.Id] = sub
	return sub
}

// now is the fake's clock: clock when set, else the time now.
func (f *fakeServer) now() time.Time {
	if !f.clock.IsZero() {
		return f.clock
	}
	return time.Now()
}

// customerSubscriptions lists a customer's subscriptions newest first, like
// OpenMeter's default activeFrom-descending order.
func (f *fakeServer) customerSubscriptions(customerID string) []om.Subscription {
	var out []om.Subscription
	for _, s := range f.subscriptions {
		if s.CustomerId == customerID {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ActiveFrom.After(out[j].ActiveFrom) })
	return out
}

// subsByStatus summarizes a customer's subscriptions as "status:key@version"
// in creation order.
func (f *fakeServer) subsByStatus(customerKey string) []string {
	subs := f.customerSubscriptions("id-" + customerKey)
	sort.Slice(subs, func(i, j int) bool { return subs[i].Id < subs[j].Id })
	out := make([]string, 0, len(subs))
	for _, s := range subs {
		out = append(out, fmt.Sprintf("%s:%s@%d", s.Status, s.Plan.Key, s.Plan.Version))
	}
	return out
}

// seedCustomer stores a customer the way serveCustomers does.
func (f *fakeServer) seedCustomer(key string) {
	k := key
	f.customers[key] = om.Customer{Id: "id-" + key, Key: &k, Name: key}
}

func equalStrings(a, b []string) bool {
	return strings.Join(a, ",") == strings.Join(b, ",")
}

func TestListSubscriptions(t *testing.T) {
	c, f := newTestClient(t)
	f.seedCustomer("cust")
	f.seedSubscription("cust", "p", om.SubscriptionStatusInactive)
	f.seedSubscription("cust", "q", om.SubscriptionStatusActive)
	subs, err := c.ListSubscriptions(context.Background(), "cust")
	if err != nil {
		t.Fatalf("ListSubscriptions: %v", err)
	}
	if len(subs) != 2 || subs[0].Plan.Key != "q" {
		t.Errorf("subscriptions = %+v, want q then p", subs)
	}
	if _, err := c.ListSubscriptions(context.Background(), "gone"); err != ErrCustomerNotFound {
		t.Errorf("missing customer: err = %v, want ErrCustomerNotFound", err)
	}
}

func TestCancelSubscriptions(t *testing.T) {
	t.Run("active is canceled immediately", func(t *testing.T) {
		c, f := newTestClient(t)
		f.seedCustomer("cust")
		f.seedSubscription("cust", "p", om.SubscriptionStatusActive)
		if err := c.CancelSubscriptions(context.Background(), "cust"); err != nil {
			t.Fatalf("CancelSubscriptions: %v", err)
		}
		if got, want := f.subsByStatus("cust"), []string{"inactive:p@1"}; !equalStrings(got, want) {
			t.Errorf("subscriptions = %v, want %v", got, want)
		}
	})

	t.Run("canceled with a scheduled successor is ended entirely", func(t *testing.T) {
		c, f := newTestClient(t)
		f.seedCustomer("cust")
		f.seedSubscription("cust", "p", om.SubscriptionStatusCanceled)
		f.seedSubscription("cust", "q", om.SubscriptionStatusScheduled)
		if err := c.CancelSubscriptions(context.Background(), "cust"); err != nil {
			t.Fatalf("CancelSubscriptions: %v", err)
		}
		// The scheduled successor is deleted; the canceled one is continued
		// and canceled now, since it cannot be canceled twice.
		if got, want := f.subsByStatus("cust"), []string{"inactive:p@1"}; !equalStrings(got, want) {
			t.Errorf("subscriptions = %v, want %v", got, want)
		}
	})

	t.Run("nothing live is a no-op", func(t *testing.T) {
		c, f := newTestClient(t)
		f.seedCustomer("cust")
		f.seedSubscription("cust", "p", om.SubscriptionStatusInactive)
		if err := c.CancelSubscriptions(context.Background(), "cust"); err != nil {
			t.Fatalf("CancelSubscriptions: %v", err)
		}
		if f.subscriptionWrites != 0 {
			t.Errorf("issued %d writes", f.subscriptionWrites)
		}
	})

	t.Run("missing customer is success", func(t *testing.T) {
		c, _ := newTestClient(t)
		if err := c.CancelSubscriptions(context.Background(), "gone"); err != nil {
			t.Fatalf("CancelSubscriptions: %v", err)
		}
	})

	t.Run("server error is transient", func(t *testing.T) {
		c, f := newTestClient(t)
		f.statusOverride = http.StatusServiceUnavailable
		if err := c.CancelSubscriptions(context.Background(), "cust"); !IsTransient(err) {
			t.Errorf("err = %v, want transient", err)
		}
	})
}

func TestClassifySubscription(t *testing.T) {
	resp := func(status int) *http.Response { return &http.Response{StatusCode: status, Header: http.Header{}} }

	if err := classifySubscription(resp(http.StatusOK), nil); err != nil {
		t.Errorf("200: %v", err)
	}

	err := classifySubscription(resp(http.StatusForbidden), []byte(`{"detail":"transition cancel in state canceled not allowed"}`))
	if !IsTransient(err) || strings.Contains(err.Error(), "authentication") {
		t.Errorf("403 = %v, want a transient state-transition error, not an auth error", err)
	}

	err = classifySubscription(resp(http.StatusConflict), []byte(`{"detail":"only_single_subscription_allowed_per_customer_at_a_time"}`))
	if !IsPermanent(err) {
		t.Errorf("409 = %v, want a permanent error", err)
	}
}
