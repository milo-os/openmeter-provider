// SPDX-License-Identifier: AGPL-3.0-only

package usagequery

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alpacahq/alpacadecimal"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/controller-runtime/pkg/client"

	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/controller"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// DefaultUsageSettleTime is how long after a moment the usage pipeline is
// taken to have all of its usage, apart from late events replayed later.
const DefaultUsageSettleTime = 2 * time.Hour

// pricer prices one billing account's usage line by line from the Offers a
// priced query names, the way an invoice bills it: for each Offer's part of
// the time range, every usage price of the Offer is priced with OpenMeter's
// rating library, tiered prices continuing from the usage since
// tierStartTime.
type pricer struct {
	milo      client.Reader
	openMeter openmeter.Client
	spec      *usagev1alpha1.UsageQuerySpec
	// customer is the account's OpenMeter customer: empty when it has none,
	// so it has no usage.
	customer openmeter.CustomerID
}

// pricedLine is a line to price: one usage price over one Offer's part of
// the time range.
type pricedLine struct {
	offer    string
	price    controller.OfferUsagePrice
	currency string
	from, to time.Time
}

// run returns the lines, or why there are none. Lines are all or nothing.
func (p *pricer) run(ctx context.Context) ([]usagev1alpha1.PricedUsageLine, string) {
	var definitions billingv1alpha1.MeterDefinitionList
	if err := p.milo.List(ctx, &definitions); err != nil {
		return nil, fmt.Sprintf("could not list MeterDefinitions: %v", err)
	}

	var todo []pricedLine
	for _, o := range p.spec.Pricing.Offers {
		var offer billingv1alpha1.Offer
		if err := p.milo.Get(ctx, client.ObjectKey{Name: o.Name}, &offer); err != nil {
			return nil, fmt.Sprintf("could not read Offer %q: %v", o.Name, err)
		}
		if offer.Spec.LaunchStage != billingv1alpha1.OfferLaunchStageGA || len(offer.Spec.ServicePricings) == 0 {
			return nil, fmt.Sprintf("Offer %q isn't published", o.Name)
		}
		prices, err := controller.OfferUsagePrices(&offer, definitions.Items)
		if err != nil {
			return nil, fmt.Sprintf("could not read the prices of Offer %q: %v", o.Name, err)
		}
		for _, price := range prices {
			todo = append(todo, pricedLine{
				offer:    o.Name,
				price:    price,
				currency: price.ServicePricing.Spec.Currency,
				// OpenMeter's billing truncates line periods to whole
				// seconds; so do these.
				from: o.StartTime.Truncate(time.Second),
				to:   o.EndTime.Truncate(time.Second),
			})
		}
	}
	if p.customer == "" || len(todo) == 0 {
		return []usagev1alpha1.PricedUsageLine{}, ""
	}

	lines := make([]*usagev1alpha1.PricedUsageLine, len(todo))
	var (
		mu   sync.Mutex
		errs []string
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(meterQueries)
	for i, l := range todo {
		g.Go(func() error {
			line, err := p.price(gctx, l)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err.Error())
				return nil
			}
			lines[i] = line
			return nil
		})
	}
	_ = g.Wait()
	if len(errs) > 0 {
		slices.Sort(errs)
		return nil, "could not price the usage: " + strings.Join(slices.Compact(errs), "; ")
	}

	out := make([]usagev1alpha1.PricedUsageLine, 0, len(lines))
	for _, l := range lines {
		if l != nil {
			out = append(out, *l)
		}
	}
	return out, ""
}

// price prices one line, or returns nil when it has no usage.
func (p *pricer) price(ctx context.Context, l pricedLine) (*usagev1alpha1.PricedUsageLine, error) {
	card := l.price.Card
	quantity, err := p.usage(ctx, card, l.from, l.to)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", l.price.ServicePricing.Name, err)
	}
	if quantity.IsZero() {
		return nil, nil
	}

	// Tiers and free allowances count the usage since tierStartTime,
	// across Offers, so an Offer change mid-period doesn't restart them.
	earlier := alpacadecimal.Zero
	tierStart := p.spec.StartTime.Time
	if p.spec.Pricing.TierStartTime != nil {
		tierStart = p.spec.Pricing.TierStartTime.Time
	}
	tierStart = tierStart.Truncate(time.Second)
	if openmeter.PriceNeedsEarlierUsage(card.Price) && tierStart.Before(l.from) {
		if earlier, err = p.usage(ctx, card, tierStart, l.from); err != nil {
			return nil, fmt.Errorf("%s: %w", l.price.ServicePricing.Name, err)
		}
	}

	cost, err := openmeter.PriceUsage(openmeter.UsageToPrice{
		Price:                 card.Price,
		UnitConfig:            card.UnitConfig,
		Discounts:             card.Discounts,
		Currency:              l.currency,
		From:                  l.from,
		To:                    l.to,
		Quantity:              quantity,
		PreLinePeriodQuantity: earlier,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", l.price.ServicePricing.Name, err)
	}

	// The quantity in the pricing's unit, before any rounding.
	converted, _ := card.UnitConfig.Apply(quantity)
	line := &usagev1alpha1.PricedUsageLine{
		Offer:                 l.offer,
		ServiceKey:            l.price.ServiceKey,
		ServicePricing:        l.price.ServicePricing.Name,
		MeterDefinition:       l.price.MeterDefinition,
		StartTime:             metav1.NewTime(l.from),
		EndTime:               metav1.NewTime(l.to),
		Quantity:              converted.String(),
		Unit:                  l.price.ServicePricing.Spec.PricingUnit,
		AmountBeforeDiscounts: cost.BeforeDiscounts.String(),
		DiscountAmount:        cost.Discount.String(),
		Amount:                cost.Amount.String(),
		Currency:              l.currency,
	}
	if m := l.price.Match; m != nil {
		line.Match = &usagev1alpha1.UsageDimensionMatch{Dimension: m.Dimension, Value: m.Value}
	}
	return line, nil
}

// usage is the customer's usage between from and to that card prices,
// through its feature's filters.
func (p *pricer) usage(ctx context.Context, card openmeter.UsageRateCard, from, to time.Time) (alpacadecimal.Decimal, error) {
	rows, err := p.openMeter.QueryMeter(ctx, openmeter.MeterQuery{
		Slug:        card.MeterSlug,
		From:        from,
		To:          to,
		CustomerIDs: []openmeter.CustomerID{p.customer},
		Filters:     card.Filters,
	})
	if err != nil {
		return alpacadecimal.Zero, fmt.Errorf("meter %s: %w", card.MeterSlug, err)
	}
	total := alpacadecimal.Zero
	for _, row := range rows {
		total = total.Add(alpacadecimal.NewFromFloat(row.Value))
	}
	return total, nil
}

// usageCompleteThrough is how far the usage pipeline has all of its usage
// at now: settle earlier, to the second.
func usageCompleteThrough(now time.Time, settle time.Duration) *metav1.Time {
	t := metav1.NewTime(now.Add(-settle).UTC().Truncate(time.Second))
	return &t
}

// errPricingNotOnPlatform is returned for a priced query made in an
// organization or project: only billing's controller prices usage.
func errPricingNotOnPlatform() error {
	return apierrors.NewForbidden(usageQueryResource, "",
		fmt.Errorf("spec.pricing can only be set on a platform query"))
}
