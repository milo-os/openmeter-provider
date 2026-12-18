// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	omv3 "github.com/openmeterio/openmeter/api/v3"
)

// Plans are written and read through OpenMeter's v3 API (see v3API): a plan
// can carry unit conversions only there.

// planListPageSize is the page size used when walking plan listings. It is
// set explicitly so the pagination loop never depends on the server default.
const planListPageSize = 100

// DesiredPlan models the OpenMeter plan we wish to have published.
type DesiredPlan struct {
	// Key is the stable identifier shared by every version of the plan
	// (the Offer UID).
	Key string
	// Name is the display name of the plan.
	Name string
	// Currency defaults to "USD".
	Currency string
	// Phases contain the rate cards (usage-based, flat fee).
	Phases []omv3.BillingPlanPhase
}

// listPlans walks every page of the non-deleted plans, filtered to key when
// it is set.
func (c *client) listPlans(ctx context.Context, key string) ([]omv3.BillingPlan, error) {
	var all []omv3.BillingPlan
	for page := 1; ; page++ {
		q := url.Values{
			"page[size]":   {strconv.Itoa(planListPageSize)},
			"page[number]": {strconv.Itoa(page)},
		}
		if key != "" {
			q.Set("filter[key]", key)
		}
		var rsp omv3.PlanPagePaginatedResponse
		if _, err := c.v3.do(ctx, http.MethodGet, "/plans", q, nil, &rsp); err != nil {
			return nil, err
		}
		all = append(all, rsp.Data...)
		if len(rsp.Data) == 0 || page*planListPageSize >= int(rsp.Meta.Page.Total) {
			return all, nil
		}
	}
}

// PlanFeatureIDs returns the ids of the features plan's rate cards reference,
// in rate card order.
func PlanFeatureIDs(plan omv3.BillingPlan) []string {
	var ids []string
	for _, phase := range plan.Phases {
		for _, rc := range phase.RateCards {
			if rc.Feature != nil && rc.Feature.Id != "" {
				ids = append(ids, rc.Feature.Id)
			}
		}
	}
	return ids
}

// StripeNontaxableTaxCode is Stripe's tax code for a product that's never
// taxed. A pricing that isn't taxable gets it on its rate card.
const StripeNontaxableTaxCode = "txcd_00000000"

// MultiplyAmount returns a fee's amount times its quantity, with as many
// decimal places as amount: the amount of a fee an Offer charges more than
// once, such as three servers at the same monthly price.
func MultiplyAmount(amount string, quantity int32) (string, error) {
	if quantity < 1 {
		return "", fmt.Errorf("quantity %d must be at least 1", quantity)
	}
	r, scale, err := parseDecimal(amount)
	if err != nil {
		return "", err
	}
	r.Mul(r, big.NewRat(int64(quantity), 1))
	return r.FloatString(scale), nil
}

func parseDecimal(s string) (*big.Rat, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return new(big.Rat), 0, nil
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, 0, fmt.Errorf("invalid decimal %q", s)
	}
	scale := 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		scale = len(s) - i - 1
	}
	return r, scale, nil
}
