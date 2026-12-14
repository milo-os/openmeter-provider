// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alpacahq/alpacadecimal"
	om "github.com/openmeterio/openmeter/api/client/go"

	omv3 "github.com/openmeterio/openmeter/api/v3"
	"github.com/openmeterio/openmeter/openmeter/billing"
	"github.com/openmeterio/openmeter/openmeter/billing/rating"
	ratingservice "github.com/openmeterio/openmeter/openmeter/billing/rating/service"
	"github.com/openmeterio/openmeter/openmeter/productcatalog"
	"github.com/openmeterio/openmeter/pkg/currencyx"
	"github.com/openmeterio/openmeter/pkg/models"
	"github.com/openmeterio/openmeter/pkg/timeutil"
)

// UsageRateCard is one usage-based rate card of a plan version, with what it
// takes to price its usage.
type UsageRateCard struct {
	// Key is the rate card key.
	Key string
	// MeterSlug and Filters select the usage the card prices: its feature's
	// meter, narrowed by the feature's group-by filters.
	MeterSlug string
	Filters   map[string]om.FilterString
	// BillingCadence overrides the subscription's cadence when set.
	BillingCadence string
	// Price is the card's price, per pricing unit.
	Price *productcatalog.Price
	// UnitConfig converts metered usage into the pricing unit, when set.
	UnitConfig *productcatalog.UnitConfig
	// Discounts is the rate card's discount, when set.
	Discounts *productcatalog.Discounts
}

// PlanUsageRateCards returns the usage-based rate cards of the plan version
// with the given id. Flat fees are left out.
func (c *client) PlanUsageRateCards(ctx context.Context, planID string) ([]UsageRateCard, error) {
	plan, err := c.GetPlan(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("get plan %s: %w", planID, err)
	}
	if len(PlanFeatureIDs(plan)) == 0 {
		return nil, nil
	}
	// Older plan versions may reference features archived since, which
	// cannot be read by id.
	features, err := c.listFeatures(ctx, nil, true)
	if err != nil {
		return nil, fmt.Errorf("list features: %w", err)
	}
	byID := make(map[string]om.Feature, len(features))
	for _, f := range features {
		byID[f.Id] = f
	}

	var out []UsageRateCard
	for _, phase := range plan.Phases {
		for _, rc := range phase.RateCards {
			if rc.Feature == nil {
				continue
			}
			feature, ok := byID[rc.Feature.Id]
			if !ok || feature.MeterSlug == nil {
				return nil, fmt.Errorf("rate card %s: feature %s not found or has no meter", rc.Key, rc.Feature.Id)
			}
			var filters map[string]om.FilterString
			if feature.AdvancedMeterGroupByFilters != nil {
				filters = *feature.AdvancedMeterGroupByFilters
			}
			card, err := NewUsageRateCard(rc, *feature.MeterSlug, filters)
			if err != nil {
				return nil, err
			}
			out = append(out, card)
		}
	}
	return out, nil
}

// NewUsageRateCard converts a usage rate card, as this provider writes it
// on a plan, into what pricing its usage takes. meterSlug and filters are
// its feature's.
func NewUsageRateCard(rc omv3.BillingRateCard, meterSlug string, filters map[string]om.FilterString) (UsageRateCard, error) {
	price, err := usagePrice(rc.Price)
	if err != nil {
		return UsageRateCard{}, fmt.Errorf("rate card %s: %w", rc.Key, err)
	}
	card := UsageRateCard{
		Key:       rc.Key,
		MeterSlug: meterSlug,
		Filters:   filters,
		Price:     price,
		Discounts: percentageDiscount(rc.Discounts),
	}
	if rc.BillingCadence != nil {
		card.BillingCadence = *rc.BillingCadence
	}
	if rc.UnitConfig != nil {
		if card.UnitConfig, err = unitConfig(*rc.UnitConfig); err != nil {
			return UsageRateCard{}, fmt.Errorf("rate card %s: %w", rc.Key, err)
		}
	}
	return card, nil
}

// usagePrice converts the usage prices this provider writes (unit and
// graduated) into OpenMeter's rating model.
func usagePrice(p omv3.BillingPrice) (*productcatalog.Price, error) {
	disc, err := p.Discriminator()
	if err != nil {
		return nil, fmt.Errorf("read price type: %w", err)
	}
	switch disc {
	case string(omv3.BillingPriceUnitTypeUnit):
		unit, err := p.AsBillingPriceUnit()
		if err != nil {
			return nil, err
		}
		amount, err := alpacadecimal.NewFromString(unit.Amount)
		if err != nil {
			return nil, fmt.Errorf("unit price amount %q: %w", unit.Amount, err)
		}
		return productcatalog.NewPriceFrom(productcatalog.UnitPrice{Amount: amount}), nil
	case string(omv3.BillingPriceGraduatedTypeGraduated):
		graduated, err := p.AsBillingPriceGraduated()
		if err != nil {
			return nil, err
		}
		tiers := make([]productcatalog.PriceTier, 0, len(graduated.Tiers))
		for _, t := range graduated.Tiers {
			var tier productcatalog.PriceTier
			if t.UpToAmount != nil {
				upTo, err := alpacadecimal.NewFromString(*t.UpToAmount)
				if err != nil {
					return nil, fmt.Errorf("tier upToAmount %q: %w", *t.UpToAmount, err)
				}
				tier.UpToAmount = &upTo
			}
			if t.UnitPrice != nil {
				amount, err := alpacadecimal.NewFromString(t.UnitPrice.Amount)
				if err != nil {
					return nil, fmt.Errorf("tier unit price %q: %w", t.UnitPrice.Amount, err)
				}
				tier.UnitPrice = &productcatalog.PriceTierUnitPrice{Amount: amount}
			}
			if t.FlatPrice != nil {
				amount, err := alpacadecimal.NewFromString(t.FlatPrice.Amount)
				if err != nil {
					return nil, fmt.Errorf("tier flat price %q: %w", t.FlatPrice.Amount, err)
				}
				tier.FlatPrice = &productcatalog.PriceTierFlatPrice{Amount: amount}
			}
			tiers = append(tiers, tier)
		}
		return productcatalog.NewPriceFrom(productcatalog.TieredPrice{
			Mode:  productcatalog.GraduatedTieredPrice,
			Tiers: tiers,
		}), nil
	}
	return nil, fmt.Errorf("unsupported usage price type %q", disc)
}

// unitConfig converts a rate card's unit conversion into OpenMeter's rating
// model.
func unitConfig(uc omv3.BillingUnitConfig) (*productcatalog.UnitConfig, error) {
	factor, err := alpacadecimal.NewFromString(uc.ConversionFactor)
	if err != nil {
		return nil, fmt.Errorf("unit conversion factor %q: %w", uc.ConversionFactor, err)
	}
	out := &productcatalog.UnitConfig{
		Operation:        productcatalog.UnitConfigOperation(uc.Operation),
		ConversionFactor: factor,
		DisplayUnit:      uc.DisplayUnit,
	}
	if uc.Rounding != nil {
		out.Rounding = productcatalog.UnitConfigRoundingMode(*uc.Rounding)
	}
	if uc.Precision != nil {
		out.Precision = *uc.Precision
	}
	return out, out.Validate()
}

// percentageDiscount converts a rate card's percentage discount into
// OpenMeter's rating model, or nil when it has none. Only percentages are
// read: the provider never writes usage discounts.
func percentageDiscount(d *omv3.BillingRateCardDiscounts) *productcatalog.Discounts {
	if d == nil || d.Percentage == nil {
		return nil
	}
	return &productcatalog.Discounts{
		Percentage: &productcatalog.PercentageDiscount{
			Percentage: models.NewPercentage(float64(*d.Percentage)),
		},
	}
}

// UsageToPrice is usage of one rate card over part of one billing period.
type UsageToPrice struct {
	// Price is the rate card's price and UnitConfig its unit conversion.
	Price      *productcatalog.Price
	UnitConfig *productcatalog.UnitConfig
	Discounts  *productcatalog.Discounts
	// Currency is the ISO 4217 code the subscription is billed in.
	Currency string
	// From is the inclusive start and To the exclusive end of the usage, all
	// within one billing period.
	From time.Time
	To   time.Time
	// Quantity is the metered usage between From and To.
	Quantity alpacadecimal.Decimal
	// PreLinePeriodQuantity is the metered usage earlier in the same billing
	// period, before From. Tiered prices continue from it.
	PreLinePeriodQuantity alpacadecimal.Decimal
}

// usageRater is OpenMeter's own rating engine, the code that prices invoice
// lines, unit conversion included. It needs no backend.
var usageRater = ratingservice.New(ratingservice.Config{UnitConfigEnabled: true})

// UsageCost is what usage costs, before taxes and credits.
type UsageCost struct {
	// Amount is what is charged: BeforeDiscounts less Discount.
	Amount alpacadecimal.Decimal
	// BeforeDiscounts is the amount at the rate card's price, before its
	// discount: the invoice line's amount.
	BeforeDiscounts alpacadecimal.Decimal
	// Discount is what the rate card's discount takes off BeforeDiscounts.
	Discount alpacadecimal.Decimal
}

// Add returns the sum of c and o.
func (c UsageCost) Add(o UsageCost) UsageCost {
	return UsageCost{
		Amount:          c.Amount.Add(o.Amount),
		BeforeDiscounts: c.BeforeDiscounts.Add(o.BeforeDiscounts),
		Discount:        c.Discount.Add(o.Discount),
	}
}

// PriceUsage returns what u costs, the way OpenMeter prices it on an invoice
// line, before taxes and credits: the line's amount, the rate card's
// discount, and what is left. A minimum commitment is not applied: u may
// cover only part of a billing period.
//
// OpenMeter's SimulateInvoice endpoint would do the same, but in
// v1.0.0-beta.232 it creates lines without a line engine and prices every
// line at 0 (`invalid line engine type`).
func PriceUsage(u UsageToPrice) (UsageCost, error) {
	if u.Price == nil {
		return UsageCost{}, errors.New("rate card has no price")
	}

	var rateCardDiscounts billing.Discounts
	if u.Discounts != nil {
		rateCardDiscounts = billing.DiscountsFromProductCatalog(*u.Discounts).UpsertCorrelationIDs()
	}

	quantity, preQuantity := u.Quantity, u.PreLinePeriodQuantity
	line := &billing.StandardLine{
		StandardLineBase: billing.StandardLineBase{
			Currency:          currencyx.FiatCode(u.Currency),
			Period:            timeutil.ClosedPeriod{From: u.From, To: u.To},
			InvoiceAt:         u.To,
			RateCardDiscounts: rateCardDiscounts,
		},
		UsageBased: &billing.UsageBasedLine{
			Price:                        u.Price,
			Quantity:                     &quantity,
			MeteredQuantity:              &quantity,
			PreLinePeriodQuantity:        &preQuantity,
			MeteredPreLinePeriodQuantity: &preQuantity,
			UnitConfig:                   u.UnitConfig,
		},
	}

	result, err := usageRater.GenerateDetailedLines(line,
		rating.WithMinimumCommitmentIgnored(),
		rating.WithCreditsMutatorDisabled())
	if err != nil {
		return UsageCost{}, fmt.Errorf("rate usage: %w", err)
	}
	t := result.Totals
	before := t.Amount.Add(t.ChargesTotal)
	return UsageCost{
		Amount:          before.Sub(t.DiscountsTotal),
		BeforeDiscounts: before,
		Discount:        t.DiscountsTotal,
	}, nil
}

// PriceNeedsEarlierUsage reports whether a price depends on the usage
// earlier in the billing period (tiered and package prices), so
// PreLinePeriodQuantity must be filled in. Unit prices do not.
func PriceNeedsEarlierUsage(p *productcatalog.Price) bool {
	return p == nil || p.Type() != productcatalog.UnitPriceType
}
