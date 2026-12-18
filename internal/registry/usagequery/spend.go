// SPDX-License-Identifier: AGPL-3.0-only

package usagequery

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alpacahq/alpacadecimal"
	"golang.org/x/sync/errgroup"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// spendCalculator prices each meter's usage the way billing invoices it: for
// every billing account, with the Offers its BillingEntitlement records it
// was on over the time range (status.offers), through the same pricer a
// priced query uses. Tiered prices count from the start of the time range.
// An account with no entitlement, or no Offer yet, has no spend.
type spendCalculator struct {
	milo      client.Reader
	openMeter openmeter.Client
	spec      *usagev1alpha1.UsageQuerySpec
	customers []accountCustomer
	projects  []string
}

// spendAccounts bounds how many accounts one query prices at once; each
// prices its lines meterQueries at a time.
const spendAccounts = 4

// spendResult is one meter's spend, or why it has none.
type spendResult struct {
	spend *usagev1alpha1.UsageSpend
	err   string
}

// meterSpendTotal accumulates one meter's spend.
type meterSpendTotal struct {
	priced     bool
	currencies map[string]bool
	cost       openmeter.UsageCost
	errs       []string
}

// run prices the meters in plans, but for those skip marks: meters whose
// usage could not be read.
func (c *spendCalculator) run(ctx context.Context, plans []meterPlan, skip []bool) []spendResult {
	results := make([]spendResult, len(plans))
	totals := make([]meterSpendTotal, len(plans))
	meters := map[string]meterPlan{}
	index := map[string]int{}
	for i, p := range plans {
		totals[i].currencies = map[string]bool{}
		if !skip[i] {
			meters[p.definition.Name] = p
			index[p.definition.Name] = i
		}
	}
	if len(meters) == 0 {
		return results
	}

	var mu sync.Mutex
	failAll := func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		for _, i := range index {
			totals[i].errs = append(totals[i].errs, msg)
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(spendAccounts)
	for _, customer := range c.customers {
		g.Go(func() error {
			offers, err := c.offers(gctx, customer.account)
			if err != nil {
				failAll(fmt.Sprintf("could not read billing account %s's offers: %v", customer.account.Name, err))
				return nil
			}
			if len(offers) == 0 {
				return nil
			}
			p := &pricer{
				milo: c.milo, openMeter: c.openMeter, offers: offers, tierStart: c.spec.StartTime.Time,
				customer: customer.id, meters: meters, projects: c.projects,
			}
			todo, problem := p.lines(gctx)
			if problem != "" {
				failAll(problem)
				return nil
			}
			lines, problem := p.price(gctx, todo)
			mu.Lock()
			defer mu.Unlock()
			for _, l := range todo {
				i := index[l.price.MeterDefinition]
				totals[i].priced = true
				totals[i].currencies[l.currency] = true
				if problem != "" {
					totals[i].errs = append(totals[i].errs, problem)
				}
			}
			for _, l := range lines {
				cost, err := lineCost(l)
				i := index[l.MeterDefinition]
				if err != nil {
					totals[i].errs = append(totals[i].errs, err.Error())
					continue
				}
				totals[i].cost = totals[i].cost.Add(cost)
			}
			return nil
		})
	}
	_ = g.Wait()

	for i, t := range totals {
		switch {
		case len(t.errs) > 0:
			slices.Sort(t.errs)
			results[i].err = "could not price the usage: " + strings.Join(slices.Compact(t.errs), "; ")
		case !t.priced:
			// No Offer prices this meter: its usage is not billed.
		case len(t.currencies) > 1:
			results[i].err = fmt.Sprintf("the billing accounts are billed in different currencies (%s)",
				strings.Join(slices.Sorted(maps.Keys(t.currencies)), ", "))
		default:
			currency := slices.Collect(maps.Keys(t.currencies))[0]
			results[i].spend = &usagev1alpha1.UsageSpend{
				Amount:                t.cost.Amount.String(),
				AmountBeforeDiscounts: t.cost.BeforeDiscounts.String(),
				DiscountAmount:        t.cost.Discount.String(),
				Currency:              currency,
			}
		}
	}
	return results
}

// lineCost is what a priced line costs.
func lineCost(l usagev1alpha1.PricedUsageLine) (cost openmeter.UsageCost, err error) {
	if cost.Amount, err = alpacadecimal.NewFromString(l.Amount); err != nil {
		return cost, fmt.Errorf("line %s: amount %q: %w", l.ServiceKey, l.Amount, err)
	}
	if cost.BeforeDiscounts, err = alpacadecimal.NewFromString(l.AmountBeforeDiscounts); err != nil {
		return cost, fmt.Errorf("line %s: amount before discounts %q: %w", l.ServiceKey, l.AmountBeforeDiscounts, err)
	}
	if cost.Discount, err = alpacadecimal.NewFromString(l.DiscountAmount); err != nil {
		return cost, fmt.Errorf("line %s: discount %q: %w", l.ServiceKey, l.DiscountAmount, err)
	}
	return cost, nil
}

// offers are the Offers the account was on over the query's time range,
// from its BillingEntitlement's history, as billing prices them for an
// invoice. None when it has no entitlement.
func (c *spendCalculator) offers(ctx context.Context, account types.NamespacedName) ([]usagev1alpha1.UsagePricingOffer, error) {
	var list billingv1alpha1.BillingEntitlementList
	if err := c.milo.List(ctx, &list, client.InNamespace(account.Namespace)); err != nil {
		return nil, err
	}
	var be *billingv1alpha1.BillingEntitlement
	for i := range list.Items {
		item := &list.Items[i]
		if item.Spec.BillingAccountRef.Name != account.Name {
			continue
		}
		// Billing allows one entitlement per account that isn't being
		// deleted.
		if be == nil || be.DeletionTimestamp != nil {
			be = item
		}
	}
	if be == nil {
		return nil, nil
	}
	return offersOver(be.Status.Offers, c.spec.StartTime.UTC(), c.spec.EndTime.UTC()), nil
}

// offersOver is the Offers that applied to each part of [start, end), from
// an account's history, covering it exactly. The first Offer covers from
// start. It's how billing's invoice run reads the history.
func offersOver(history []billingv1alpha1.OfferPeriod, start, end time.Time) []usagev1alpha1.UsagePricingOffer {
	var out []usagev1alpha1.UsagePricingOffer
	for i, o := range history {
		from, to := o.From.UTC(), end
		if i+1 < len(history) {
			to = history[i+1].From.UTC()
		}
		if from.Before(start) || i == 0 {
			from = start
		}
		if to.After(end) {
			to = end
		}
		if !from.Before(to) {
			continue
		}
		out = append(out, usagev1alpha1.UsagePricingOffer{Name: o.Name, StartTime: metav1.NewTime(from), EndTime: metav1.NewTime(to)})
	}
	return out
}

// totalSpend adds up the meters' spend. It returns an error message instead
// when any meter's usage or spend could not be read, or the meters are billed
// in different currencies, so a partial total is never shown as the whole.
// Meters no plan prices add nothing; with none priced there is no total. The
// amount before discounts and the discount are added up only when every
// priced meter has them.
func totalSpend(meters []usagev1alpha1.MeterUsage) (*usagev1alpha1.UsageSpend, string) {
	var unreadable []string
	currencies := map[string]bool{}
	var total openmeter.UsageCost
	withBreakdown := true
	for _, m := range meters {
		if m.Error != "" || m.SpendError != "" {
			unreadable = append(unreadable, m.MeterDefinition)
			continue
		}
		if m.Spend == nil {
			continue
		}
		cost, breakdown, err := spendCost(m.Spend)
		if err != nil {
			unreadable = append(unreadable, m.MeterDefinition)
			continue
		}
		currencies[m.Spend.Currency] = true
		total = total.Add(cost)
		withBreakdown = withBreakdown && breakdown
	}
	switch {
	case len(unreadable) > 0:
		return nil, "the spend of these meters could not be read: " + strings.Join(unreadable, ", ")
	case len(currencies) > 1:
		return nil, fmt.Sprintf("the meters are billed in different currencies (%s)",
			strings.Join(slices.Sorted(maps.Keys(currencies)), ", "))
	case len(currencies) == 0:
		return nil, ""
	}
	out := &usagev1alpha1.UsageSpend{Amount: total.Amount.String(), Currency: slices.Collect(maps.Keys(currencies))[0]}
	if withBreakdown {
		out.AmountBeforeDiscounts = total.BeforeDiscounts.String()
		out.DiscountAmount = total.Discount.String()
	}
	return out, ""
}

// spendCost parses a meter's spend. breakdown reports whether it has the
// amount before discounts and the discount.
func spendCost(s *usagev1alpha1.UsageSpend) (cost openmeter.UsageCost, breakdown bool, err error) {
	if cost.Amount, err = alpacadecimal.NewFromString(s.Amount); err != nil {
		return cost, false, err
	}
	if s.AmountBeforeDiscounts == "" || s.DiscountAmount == "" {
		return cost, false, nil
	}
	if cost.BeforeDiscounts, err = alpacadecimal.NewFromString(s.AmountBeforeDiscounts); err != nil {
		return cost, false, err
	}
	if cost.Discount, err = alpacadecimal.NewFromString(s.DiscountAmount); err != nil {
		return cost, false, err
	}
	return cost, true, nil
}
