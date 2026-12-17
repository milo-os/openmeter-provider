// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"fmt"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// OfferUsagePrice is one usage price of a published Offer, with what
// pricing its usage takes: the same rate card the Offer's plan carries, so
// usage priced from the Offer costs what OpenMeter would charge for it.
type OfferUsagePrice struct {
	// ServicePricing is the snapshot of the Offer line the price is from.
	ServicePricing billingv1alpha1.ServicePricingSnapshot
	// ServiceKey is the Offer line's key: the pricing's name in a snapshot
	// taken before keys existed.
	ServiceKey string
	// Match is the dimension value the rate is for, or nil for the
	// catch-all rate and a pricing with one rate.
	Match *billingv1alpha1.DimensionMatch
	// MeterDefinition is the name of the MeterDefinition the usage is read
	// from.
	MeterDefinition string
	// Card is the rate card: its meter, filters, price, unit conversion and
	// discount.
	Card openmeter.UsageRateCard
}

// OfferUsagePrices returns the usage prices of a published Offer, in the
// Offer's order. definitions are the MeterDefinitions its pricings read.
func OfferUsagePrices(offer *billingv1alpha1.Offer, definitions []billingv1alpha1.MeterDefinition) ([]OfferUsagePrice, error) {
	meters := make(map[string]meterInfo, len(definitions))
	definitionByMeter := make(map[string]string, len(definitions))
	for i := range definitions {
		md := &definitions[i]
		if md.Spec.MeterName == "" {
			continue
		}
		meters[md.Spec.MeterName] = meterInfo{
			Name:       md.Spec.MeterName,
			Slug:       openmeter.MeterSlug(md.Spec.MeterName),
			Dimensions: md.Spec.Measurement.Dimensions,
		}
		definitionByMeter[md.Spec.MeterName] = md.Name
	}

	mapping, err := buildOfferMapping(offer, meters)
	if err != nil {
		return nil, err
	}
	cards := map[string]int{}
	rateCards := mapping.Plan.Phases[0].RateCards
	for i, rc := range rateCards {
		cards[rc.Key] = i
	}
	features := map[string]openmeter.DesiredFeature{}
	for _, f := range mapping.Features {
		features[f.Key] = f
	}

	out := make([]OfferUsagePrice, 0, len(mapping.usagePrices))
	for _, src := range mapping.usagePrices {
		feature, ok := features[mapping.CardFeatures[src.cardKey]]
		if !ok {
			return nil, fmt.Errorf("offer %q: rate card %s has no feature", offer.Name, src.cardKey)
		}
		card, err := openmeter.NewUsageRateCard(rateCards[cards[src.cardKey]], feature.MeterSlug, feature.AdvancedMeterGroupByFilters)
		if err != nil {
			return nil, fmt.Errorf("offer %q: %w", offer.Name, err)
		}
		out = append(out, OfferUsagePrice{
			ServicePricing:  src.pricing,
			ServiceKey:      serviceKey(src.pricing),
			Match:           src.match,
			MeterDefinition: definitionByMeter[src.pricing.Spec.Metric],
			Card:            card,
		})
	}
	return out, nil
}

// serviceKey is an Offer line's key: its snapshot's, or the pricing's name
// in a snapshot taken before keys existed. A draft's line at a location that
// isn't given a key has its location in it, as billing's does.
func serviceKey(sp billingv1alpha1.ServicePricingSnapshot) string {
	switch {
	case sp.Key != "":
		return sp.Key
	case sp.Location != "":
		return sp.Name + "-" + sp.Location
	}
	return sp.Name
}
