// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alpacahq/alpacadecimal"
	om "github.com/openmeterio/openmeter/api/client/go"
	omv3 "github.com/openmeterio/openmeter/api/v3"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// This file is the pure translation of a GA Offer snapshot into the OpenMeter
// objects that bill it: one plan with a single phase, plus the usage features
// its rate cards point at. It performs no I/O, so every validation failure is
// reported before anything is written to OpenMeter.

const (
	// openMeterKeyMaxLen is OpenMeter's limit for feature and rate card keys.
	openMeterKeyMaxLen = 64
	// keyHashLen is the number of hex characters of the definition hash
	// appended to generated keys.
	keyHashLen = 10

	planPhaseKey       = "default_phase"
	planPhaseName      = "Default Phase"
	usageBillingPeriod = "P1M"

	metadataMeterName = "miloapis.com/meter-name"
)

// errMeterNotFound marks a usage pricing whose metric has no MeterDefinition
// yet. It is the only mapping failure that resolves on its own (the meter is
// usually created alongside the Offer), so callers retry it quickly.
var errMeterNotFound = errors.New("meter definition not found")

// invalidOfferError marks an Offer snapshot that cannot be represented in
// OpenMeter. GA Offers are immutable, so it never resolves without a new
// Offer (or a provider upgrade); callers back off.
type invalidOfferError struct{ msg string }

func (e *invalidOfferError) Error() string { return e.msg }

func invalidOffer(format string, args ...any) error {
	return &invalidOfferError{msg: fmt.Sprintf(format, args...)}
}

// meterInfo is what the mapping needs to know about a MeterDefinition.
type meterInfo struct {
	// Name is the canonical spec.meterName.
	Name string
	// Slug is the OpenMeter meter slug derived from Name.
	Slug string
	// Dimensions are the meter's group-by keys; filters on anything else
	// are rejected by OpenMeter.
	Dimensions []string
}

// offerMapping is the full OpenMeter projection of a GA Offer.
type offerMapping struct {
	// Plan is the plan to publish. Its usage rate cards reference their
	// features by id, which only exists once the features are created: see
	// setFeatureIDs.
	Plan openmeter.DesiredPlan
	// Features are the usage features referenced by Plan, deduplicated, in
	// rate card order.
	Features []openmeter.DesiredFeature
	// MeterSlugs are the distinct meters the features are bound to.
	MeterSlugs []string
	// CardFeatures maps each usage rate card key to its feature key.
	CardFeatures map[string]string
	// TaxCodes are the distinct Stripe tax codes the rate cards are taxed
	// by, in rate card order. Each needs an OpenMeter tax code: see
	// setTaxCodeIDs.
	TaxCodes []string
	// CardTaxCodes maps each rate card key with its own tax to its Stripe
	// tax code.
	CardTaxCodes map[string]string
	// usagePrices is the Offer line and rate of each usage rate card, in
	// rate card order.
	usagePrices []usagePriceSource
}

// setTaxCodeIDs points each taxed rate card at its OpenMeter tax code, given
// the ids of the tax codes by Stripe tax code.
func (m offerMapping) setTaxCodeIDs(idsByCode map[string]string) error {
	for _, phase := range m.Plan.Phases {
		for i := range phase.RateCards {
			card := &phase.RateCards[i]
			code, ok := m.CardTaxCodes[card.Key]
			if !ok {
				continue
			}
			id, ok := idsByCode[code]
			if !ok {
				return fmt.Errorf("rate card %q: tax code %q was not created", card.Key, code)
			}
			card.TaxConfig = &omv3.TaxCodeConfig{Code: &omv3.TaxCodeReference{Id: id}}
		}
	}
	return nil
}

// stripeTaxCode is the Stripe tax code a pricing's charges are taxed by:
// its own code, Stripe's nontaxable code when it isn't taxable, or "" for
// the billing profile's default.
func stripeTaxCode(sp billingv1alpha1.ServicePricingSnapshot) string {
	tax := sp.Spec.Tax
	switch {
	case !tax.IsTaxable():
		return openmeter.StripeNontaxableTaxCode
	case tax != nil:
		return tax.Code
	}
	return ""
}

// setFeatureIDs points each usage rate card at its feature, given the ids of
// the created features by key.
func (m offerMapping) setFeatureIDs(idsByKey map[string]string) error {
	for _, phase := range m.Plan.Phases {
		for i := range phase.RateCards {
			card := &phase.RateCards[i]
			featureKey, ok := m.CardFeatures[card.Key]
			if !ok {
				continue
			}
			id, ok := idsByKey[featureKey]
			if !ok {
				return fmt.Errorf("rate card %q: feature %q was not created", card.Key, featureKey)
			}
			card.Feature = &omv3.FeatureReference{Id: id}
		}
	}
	return nil
}

// planKeyForOffer is the OpenMeter plan key of an Offer. The UID is stable for
// the Offer's lifetime and never reused, and OpenMeter keys forbid hyphens.
func planKeyForOffer(offer *billingv1alpha1.Offer) string {
	return strings.ReplaceAll(string(offer.UID), "-", "_")
}

// buildOfferMapping translates offer into its OpenMeter plan and features.
// meters is keyed by spec.meterName. It returns an error wrapping
// errMeterNotFound when a metric has no MeterDefinition, and an
// *invalidOfferError when the snapshot cannot be represented.
func buildOfferMapping(offer *billingv1alpha1.Offer, meters map[string]meterInfo) (offerMapping, error) {
	if len(offer.Spec.ServicePricings) == 0 {
		return offerMapping{}, invalidOffer("offer %q has no servicePricings snapshot", offer.Name)
	}

	b := &mappingBuilder{
		offer:         offer,
		meters:        meters,
		rateCardKeys:  map[string]string{},
		featureByKey:  map[string]int{},
		pricedMetrics: map[string]string{},
		cardFeatures:  map[string]string{},
		cardTaxCodes:  map[string]string{},
	}
	feeKeys := flatFeeKeys(offer.Spec.ServicePricings)
	for i, sp := range offer.Spec.ServicePricings {
		var err error
		switch sp.Spec.ChargeType {
		case billingv1alpha1.ChargeTypeUsage:
			err = b.addUsage(sp)
		case billingv1alpha1.ChargeTypeOneTime, billingv1alpha1.ChargeTypeRecurring:
			err = b.addFlatFee(sp, feeKeys[i])
		default:
			// ServicePricingSpec.chargeType is enum validated, so this is
			// only reachable for a snapshot written by a newer API version.
			err = invalidOffer("service pricing %q: unsupported charge type %q", sp.Name, sp.Spec.ChargeType)
		}
		if err != nil {
			return offerMapping{}, err
		}
	}

	name := offer.Annotations[billingv1alpha1.DisplayNameAnnotation]
	if name == "" {
		name = offer.Name
	}
	return offerMapping{
		Plan: openmeter.DesiredPlan{
			Key:      planKeyForOffer(offer),
			Name:     name,
			Currency: "USD",
			Phases: []omv3.BillingPlanPhase{{
				Key:       planPhaseKey,
				Name:      planPhaseName,
				RateCards: b.rateCards,
			}},
		},
		Features:     b.features,
		MeterSlugs:   b.meterSlugs,
		CardFeatures: b.cardFeatures,
		TaxCodes:     b.taxCodes,
		CardTaxCodes: b.cardTaxCodes,
		usagePrices:  b.usagePrices,
	}, nil
}

// mappingBuilder accumulates rate cards and features across service pricings.
type mappingBuilder struct {
	offer  *billingv1alpha1.Offer
	meters map[string]meterInfo

	rateCards []omv3.BillingRateCard
	// cardFeatures maps each usage rate card key to its feature key.
	cardFeatures map[string]string
	// cardTaxCodes maps each rate card key with its own tax to its Stripe
	// tax code, and taxCodes lists the distinct codes in order.
	cardTaxCodes map[string]string
	taxCodes     []string
	// rateCardKeys maps each used rate card key to the pricing that
	// produced it. OpenMeter rejects duplicate keys within a phase.
	rateCardKeys map[string]string

	features     []openmeter.DesiredFeature
	featureByKey map[string]int
	meterSlugs   []string

	// pricedMetrics maps each metric to the usage pricing that bills it.
	pricedMetrics map[string]string

	// usagePrices records, for each usage rate card in order, the Offer
	// line and rate it came from.
	usagePrices []usagePriceSource
}

// usagePriceSource is the Offer line and rate a usage rate card prices.
type usagePriceSource struct {
	cardKey string
	pricing billingv1alpha1.ServicePricingSnapshot
	match   *billingv1alpha1.DimensionMatch
}

func (b *mappingBuilder) claimRateCardKey(key, pricing string) error {
	if prev, dup := b.rateCardKeys[key]; dup {
		return invalidOffer("offer %q: service pricings %q and %q map to the same OpenMeter rate card key %q",
			b.offer.Name, prev, pricing, key)
	}
	b.rateCardKeys[key] = pricing
	return nil
}

func (b *mappingBuilder) addFeature(f openmeter.DesiredFeature) {
	if _, seen := b.featureByKey[f.Key]; seen {
		return
	}
	b.featureByKey[f.Key] = len(b.features)
	b.features = append(b.features, f)
	if !slices.Contains(b.meterSlugs, f.MeterSlug) {
		b.meterSlugs = append(b.meterSlugs, f.MeterSlug)
	}
}

// addUsage maps a Usage pricing to one usage-based rate card per rate, each
// bound to a feature that selects exactly the usage that rate prices.
//
// PricingRate semantics: a rate with Match prices usage whose dimension
// equals the value; the unmatched rate is the catch-all for everything the
// matched rates do not cover. Features are evaluated independently by
// OpenMeter, so the catch-all must explicitly exclude the matched values
// ($nin) — an unfiltered catch-all would bill matched usage twice. For the
// same reason the matched rates must partition one dimension: matches on two
// different dimensions overlap (an event can match both) and are rejected,
// as are duplicate values and more than one catch-all. A metric may be
// priced by only one Usage pricing per Offer, again to rule out overlap.
func (b *mappingBuilder) addUsage(sp billingv1alpha1.ServicePricingSnapshot) error {
	meter, ok := b.meters[sp.Spec.Metric]
	if !ok {
		return fmt.Errorf("service pricing %q: metric %q: %w", sp.Name, sp.Spec.Metric, errMeterNotFound)
	}
	if prev, dup := b.pricedMetrics[sp.Spec.Metric]; dup {
		return invalidOffer("offer %q: service pricings %q and %q both price metric %q; usage would be billed twice",
			b.offer.Name, prev, sp.Name, sp.Spec.Metric)
	}
	b.pricedMetrics[sp.Spec.Metric] = sp.Name
	if len(sp.Spec.Rates) == 0 {
		return invalidOffer("service pricing %q: usage pricing has no rates", sp.Name)
	}
	conversion, err := unitConversion(sp)
	if err != nil {
		return err
	}

	// Validate the rate set and collect the matched values.
	var dimension string
	var matched []string
	catchAll := -1
	for i, rate := range sp.Spec.Rates {
		if rate.Match == nil {
			if catchAll >= 0 {
				return invalidOffer("service pricing %q: rates %d and %d are both unmatched; only one catch-all rate is allowed",
					sp.Name, catchAll, i)
			}
			catchAll = i
			continue
		}
		switch {
		case dimension == "":
			dimension = rate.Match.Dimension
		case dimension != rate.Match.Dimension:
			return invalidOffer("service pricing %q: rates match on dimensions %q and %q; matches must share one dimension so rates do not overlap",
				sp.Name, dimension, rate.Match.Dimension)
		}
		if slices.Contains(matched, rate.Match.Value) {
			return invalidOffer("service pricing %q: dimension %q value %q is matched by more than one rate",
				sp.Name, dimension, rate.Match.Value)
		}
		matched = append(matched, rate.Match.Value)
	}
	if dimension != "" && dimension != billingv1alpha1.SystemDimensionProjectName &&
		!slices.Contains(meter.Dimensions, dimension) {
		return invalidOffer("service pricing %q: dimension %q is not declared on meter %q (dimensions: %v)",
			sp.Name, dimension, meter.Name, meter.Dimensions)
	}

	if _, err := resolveDiscount(sp); err != nil {
		return err
	}

	// Feature filters are keyed by the meter's group-by key for the
	// dimension, which the MeterDefinition controller derives with the same
	// openmeter.GroupByKey (identity for plain identifiers like "region").
	filterKey := openmeter.GroupByKey(dimension)
	for _, rate := range sp.Spec.Rates {
		var filters map[string]om.FilterString
		var label string
		switch {
		case rate.Match != nil:
			value := rate.Match.Value
			filters = map[string]om.FilterString{filterKey: {Eq: &value}}
			label = fmt.Sprintf("%s=%s", dimension, value)
		case len(matched) > 0:
			others := slices.Clone(matched)
			slices.Sort(others)
			filters = map[string]om.FilterString{filterKey: {Nin: &others}}
			label = fmt.Sprintf("%s not in (%s)", dimension, strings.Join(others, ", "))
		}

		feature, err := usageFeature(meter, filters, label)
		if err != nil {
			return err
		}
		b.addFeature(feature)

		price, err := usagePrice(sp.Name, rate)
		if err != nil {
			return err
		}

		discounts, err := resolveDiscount(sp)
		if err != nil {
			return err
		}

		name := lineName(sp)
		if label != "" {
			name = fmt.Sprintf("%s (%s)", name, label)
		}
		cadence := usageBillingPeriod
		description := fmt.Sprintf("ServicePricing %s (%s), priced per %s", sp.Name, sp.Spec.ServiceRef, sp.Spec.PricingUnit)
		if err := b.claimRateCardKey(feature.Key, sp.Name); err != nil {
			return err
		}
		b.cardFeatures[feature.Key] = feature.Key
		b.usagePrices = append(b.usagePrices, usagePriceSource{cardKey: feature.Key, pricing: sp, match: rate.Match})
		b.taxRateCard(feature.Key, sp)
		b.rateCards = append(b.rateCards, omv3.BillingRateCard{
			Key:            feature.Key,
			Name:           name,
			Description:    &description,
			BillingCadence: &cadence,
			Price:          price,
			UnitConfig:     conversion,
			Discounts:      discounts,
		})
	}
	return nil
}

// resolveDiscount reads the discount for a service pricing snapshot and validates it.
// Omitting discount or percentage 0 maps to no discount on the rate card.
func resolveDiscount(sp billingv1alpha1.ServicePricingSnapshot) (*omv3.BillingRateCardDiscounts, error) {
	discount := sp.Discount
	if discount == nil {
		return nil, nil
	}
	// Upstream CRD validation (+kubebuilder:validation:Minimum=0, Maximum=100) and
	// billing's offer controller already reject out-of-range discounts; checked here
	// as a defensive backstop.
	if discount.Percentage < 0 || discount.Percentage > 100 {
		return nil, invalidOffer("service pricing %q: discount percentage %d is invalid; must be between 0 and 100", sp.Name, discount.Percentage)
	}
	if discount.Percentage == 0 {
		return nil, nil
	}
	pct := float32(discount.Percentage)
	return &omv3.BillingRateCardDiscounts{
		Percentage: &pct,
	}, nil
}

// usagePrice maps a PricingRate to an OpenMeter usage price.
//
// Tier bounds: Milo documents upTo as an exclusive upper bound, while
// OpenMeter's upToAmount is inclusive ("up to and including"). For the
// continuous quantities Milo meters the two agree everywhere except the
// single boundary point, and the Amberflo provider (startAfterUnit = upTo)
// makes the same inclusive choice, so the bound is passed through unchanged.
func usagePrice(pricing string, rate billingv1alpha1.PricingRate) (omv3.BillingPrice, error) {
	var price omv3.BillingPrice
	switch {
	case rate.Flat != "" && len(rate.Tiered) > 0:
		return price, invalidOffer("service pricing %q: a rate sets both flat and tiered", pricing)
	case rate.Flat != "":
		err := price.FromBillingPriceUnit(omv3.BillingPriceUnit{
			Type:   omv3.BillingPriceUnitTypeUnit,
			Amount: rate.Flat,
		})
		return price, err
	case len(rate.Tiered) > 0:
		tiers := make([]omv3.BillingPriceTier, 0, len(rate.Tiered))
		for i, band := range rate.Tiered {
			tier := omv3.BillingPriceTier{UnitPrice: &omv3.BillingPriceUnit{
				Type:   omv3.BillingPriceUnitTypeUnit,
				Amount: band.Rate,
			}}
			if band.UpTo != "" {
				upTo := band.UpTo
				tier.UpToAmount = &upTo
			} else if i != len(rate.Tiered)-1 {
				return price, invalidOffer("service pricing %q: only the last tier may omit upTo", pricing)
			}
			tiers = append(tiers, tier)
		}
		err := price.FromBillingPriceGraduated(omv3.BillingPriceGraduated{
			Type:  omv3.BillingPriceGraduatedTypeGraduated,
			Tiers: tiers,
		})
		return price, err
	default:
		return price, invalidOffer("service pricing %q: a rate must set flat or tiered", pricing)
	}
}

// unitConversion maps a Usage pricing's unitConversion to the rate card's
// unit_config: OpenMeter divides the metered usage by the factor before the
// rates apply, so rates and tier bounds stay in pricingUnit and invoices
// show the converted quantity. Nil when the meter already measures in
// pricingUnit.
func unitConversion(sp billingv1alpha1.ServicePricingSnapshot) (*omv3.BillingUnitConfig, error) {
	c := sp.Spec.UnitConversion
	if c == nil {
		return nil, nil
	}
	factor, err := alpacadecimal.NewFromString(c.MeterUnitsPerPricingUnit)
	if err != nil || !factor.IsPositive() {
		return nil, invalidOffer("service pricing %q: unitConversion.meterUnitsPerPricingUnit %q is not a positive decimal",
			sp.Name, c.MeterUnitsPerPricingUnit)
	}
	displayUnit := sp.Spec.PricingUnit
	return &omv3.BillingUnitConfig{
		Operation:        omv3.BillingUnitConfigOperationDivide,
		ConversionFactor: c.MeterUnitsPerPricingUnit,
		DisplayUnit:      &displayUnit,
	}, nil
}

// addFlatFee maps a OneTime or Recurring pricing to a flat-fee rate card.
// OneTime cards carry no cadence, so OpenMeter charges them once when the
// subscription starts (BillingAccountActivation is the only trigger), in
// advance. A Recurring card is charged every month, quarter or year, its
// pricing's interval, in advance or in arrears as its snapshot's
// billingTiming says (in advance without one: see feeInArrears). The plan bills monthly, which divides both longer cadences, as
// OpenMeter requires.
func (b *mappingBuilder) addFlatFee(sp billingv1alpha1.ServicePricingSnapshot, key string) error {
	if sp.Spec.Amount == "" {
		return invalidOffer("service pricing %q: %s pricing has no amount", sp.Name, sp.Spec.ChargeType)
	}
	// A fee with periods is a rate card like any other: the entitlement
	// controller removes it from the subscription once its last period ends
	// (see feeEnds).
	discounts, err := resolveDiscount(sp)
	if err != nil {
		return err
	}
	name := feeName(sp)
	amount, err := openmeter.MultiplyAmount(sp.Spec.Amount, feeQuantity(sp))
	if err != nil {
		return invalidOffer("service pricing %q: %v", sp.Name, err)
	}
	description := fmt.Sprintf("ServicePricing %s", sp.Name)
	if sp.Spec.ServiceRef != "" {
		description = fmt.Sprintf("ServicePricing %s (%s)", sp.Name, sp.Spec.ServiceRef)
	}
	// v1 charged flat fees in advance by default; v3 defaults to arrears,
	// so the term is always set.
	paymentTerm := omv3.BillingPricePaymentTermInAdvance
	if feeInArrears(sp) {
		paymentTerm = omv3.BillingPricePaymentTermInArrears
	}
	card := omv3.BillingRateCard{
		Key:         key,
		Name:        name,
		Description: &description,
		PaymentTerm: &paymentTerm,
		Discounts:   discounts,
	}
	if err := card.Price.FromBillingPriceFlat(omv3.BillingPriceFlat{
		Type:   omv3.BillingPriceFlatTypeFlat,
		Amount: amount,
	}); err != nil {
		return fmt.Errorf("service pricing %q: encode price: %w", sp.Name, err)
	}
	switch sp.Spec.ChargeType {
	case billingv1alpha1.ChargeTypeRecurring:
		cadence, ok := feeCadence(sp.Spec.Interval)
		if !ok {
			return invalidOffer("service pricing %q: unsupported recurring interval %q", sp.Name, sp.Spec.Interval)
		}
		card.BillingCadence = &cadence
	case billingv1alpha1.ChargeTypeOneTime:
		if sp.Spec.Trigger != "" {
			description += fmt.Sprintf(", charged on %s", sp.Spec.Trigger)
			card.Description = &description
		}
	}

	if err := b.claimRateCardKey(key, sp.Name); err != nil {
		return err
	}
	b.taxRateCard(key, sp)
	b.rateCards = append(b.rateCards, card)
	return nil
}

// taxRateCard records the Stripe tax code of the rate card key, from sp's
// tax. A pricing without tax is left to the billing profile's default.
func (b *mappingBuilder) taxRateCard(key string, sp billingv1alpha1.ServicePricingSnapshot) {
	code := stripeTaxCode(sp)
	if code == "" {
		return
	}
	b.cardTaxCodes[key] = code
	if !slices.Contains(b.taxCodes, code) {
		b.taxCodes = append(b.taxCodes, code)
	}
}

// flatFeeKeys is the rate card key of each of an Offer's fees, by its place
// in pricings. It's also the fee's subscription item's key, so it can't
// change for a fee that's already on one: that's its pricing's name. A
// pricing can be on an Offer more than once, such as at two locations. Each
// line at a location, and any after the first of the same pricing, is keyed
// by its own service key instead.
func flatFeeKeys(pricings []billingv1alpha1.ServicePricingSnapshot) map[int]string {
	keys := map[int]string{}
	seen := map[string]bool{}
	for i, sp := range pricings {
		if sp.Spec.ChargeType == billingv1alpha1.ChargeTypeUsage {
			continue
		}
		identity := sp.Name
		if sp.Location != "" || seen[sp.Name] {
			identity = serviceKey(sp)
		}
		seen[sp.Name] = true
		keys[i] = boundedKey(sanitizeKeyPart(identity), "flat_fee", identity)
	}
	return keys
}

// feeEndsAt is when a Recurring fee charged for periods intervals from
// startsAt stops: periods intervals after startsAt, on startsAt's day of
// the month, or the month's last day when it's shorter. It matches
// billing's validation.FeeEndsAt, which status.contract.fees[].endsAt
// shows.
func feeEndsAt(startsAt time.Time, interval billingv1alpha1.ChargeInterval, periods int32) time.Time {
	start := startsAt.UTC()
	months := int(periods)
	switch interval {
	case billingv1alpha1.ChargeIntervalQuarterly:
		months *= 3
	case billingv1alpha1.ChargeIntervalAnnual:
		months *= 12
	}
	first := time.Date(start.Year(), start.Month()+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	day := start.Day()
	if last := first.AddDate(0, 1, -1).Day(); day > last {
		day = last
	}
	return time.Date(first.Year(), first.Month(), day,
		start.Hour(), start.Minute(), start.Second(), start.Nanosecond(), time.UTC)
}

// intervalMonths is how many months a Recurring fee's period is.
func intervalMonths(interval billingv1alpha1.ChargeInterval) int {
	switch interval {
	case billingv1alpha1.ChargeIntervalQuarterly:
		return 3
	case billingv1alpha1.ChargeIntervalAnnual:
		return 12
	default:
		return 1
	}
}

// nextBillingDate is the first date on or after t that a fee charged every
// interval bills on, for a subscription anchored on invoiceDay (1 to 28):
// that day of every month, of January, April, July and October, or of
// January, as OpenMeter counts periods from the January 2025 anchor
// (subscriptionBillingAnchor). Billing's validation.NextBillingDate is the
// same.
func nextBillingDate(t time.Time, invoiceDay int, interval billingv1alpha1.ChargeInterval) time.Time {
	t = t.UTC()
	date := time.Date(t.Year(), time.January, invoiceDay, 0, 0, 0, 0, time.UTC)
	for date.After(t) {
		date = date.AddDate(-1, 0, 0)
	}
	for date.Before(t) {
		date = date.AddDate(0, intervalMonths(interval), 0)
	}
	return date
}

// feeEnds are the Offer's Recurring fees that run for a set number of
// periods, with when each ends, counted from startsAt: the contract's start,
// or the subscription's for an account without a contract. A contract
// billed on the invoice day (invoiceDay above 0) counts them from each fee's
// first billing date instead, after the prorated first period. Keyed by item
// key, with each fee's name for events.
func feeEnds(offer *billingv1alpha1.Offer, startsAt time.Time, invoiceDay int) ([]openmeter.FeeEnd, map[string]string) {
	var ends []openmeter.FeeEnd
	names := map[string]string{}
	keys := flatFeeKeys(offer.Spec.ServicePricings)
	for i, sp := range offer.Spec.ServicePricings {
		if sp.Spec.ChargeType != billingv1alpha1.ChargeTypeRecurring || sp.Periods <= 0 {
			continue
		}
		key := keys[i]
		from := startsAt
		if invoiceDay > 0 {
			from = nextBillingDate(startsAt, invoiceDay, sp.Spec.Interval)
		}
		ends = append(ends, openmeter.FeeEnd{ItemKey: key, EndsAt: feeEndsAt(from, sp.Spec.Interval, sp.Periods)})
		names[key] = feeDisplayName(sp)
	}
	return ends, names
}

// feeDisplayName is how events name a fee: its display name, or its pricing.
func feeDisplayName(sp billingv1alpha1.ServicePricingSnapshot) string {
	if sp.Spec.DisplayName != "" {
		return sp.Spec.DisplayName
	}
	return sp.Name
}

// feeInArrears reports whether a fee is billed in arrears: a Recurring fee
// whose snapshot says InArrears. A snapshot without billingTiming, one taken
// before it existed or whose Offer didn't set it, is billed in advance, as
// billing's validation.SnapshotBillingTiming reads it; OneTime fees always
// are.
func feeInArrears(sp billingv1alpha1.ServicePricingSnapshot) bool {
	return sp.Spec.ChargeType == billingv1alpha1.ChargeTypeRecurring &&
		sp.BillingTiming == billingv1alpha1.BillingTimingInArrears
}

// feeCadence is a Recurring fee's billing cadence, from its pricing's
// interval: monthly (or unset, from before intervals had a choice),
// quarterly or annual. ok is false for any other.
func feeCadence(interval billingv1alpha1.ChargeInterval) (cadence string, ok bool) {
	switch interval {
	case "", billingv1alpha1.ChargeIntervalMonthly:
		return usageBillingPeriod, true
	case billingv1alpha1.ChargeIntervalQuarterly:
		return "P3M", true
	case billingv1alpha1.ChargeIntervalAnnual:
		return "P1Y", true
	}
	return "", false
}

// feeQuantity is how many of a fee an Offer charges: its snapshot's
// quantity, or 1 for a snapshot taken before quantities existed.
func feeQuantity(sp billingv1alpha1.ServicePricingSnapshot) int32 {
	if sp.Quantity > 0 {
		return sp.Quantity
	}
	return 1
}

// lineName is what a pricing's invoice lines are called: its display name,
// or its name without one. OpenMeter names invoice lines after rate cards,
// and the name is printed on the customer's invoice, so it never carries the
// pricing's SKU: that's internal, for tracking and reporting.
func lineName(sp billingv1alpha1.ServicePricingSnapshot) string {
	if sp.Spec.DisplayName != "" {
		return sp.Spec.DisplayName
	}
	return sp.Name
}

// feeName is a fee's rate card name, which OpenMeter uses for its invoice
// lines: its lineName, with its quantity in its pricingUnit when it has
// one ("Cross connect: 4 port × $300.00"), or as a count when it's charged
// more than once ("Dedicated server × 3"). The amount on the rate card is
// the fee's total, so the name is where the unit price shows.
func feeName(sp billingv1alpha1.ServicePricingSnapshot) string {
	name := lineName(sp)
	quantity := feeQuantity(sp)
	switch {
	case sp.Spec.PricingUnit != "":
		return fmt.Sprintf("%s: %d %s × $%s", name, quantity, sp.Spec.PricingUnit, sp.Spec.Amount)
	case quantity > 1:
		return fmt.Sprintf("%s × %d", name, quantity)
	default:
		return name
	}
}

// usageFeature builds the feature for meter restricted by filters (nil for
// all usage). Features are shared across Offers and immutable in OpenMeter,
// so the key is derived from the full definition — meter slug plus filters —
// via a hash suffix: the same definition always yields the same key, and two
// different definitions (e.g. "us-east" vs "us.east", or catch-alls excluding
// different value sets) never share one.
func usageFeature(meter meterInfo, filters map[string]om.FilterString, label string) (openmeter.DesiredFeature, error) {
	identity, err := json.Marshal(struct {
		Meter   string                     `json:"meter"`
		Filters map[string]om.FilterString `json:"filters,omitempty"`
	}{meter.Slug, filters})
	if err != nil {
		return openmeter.DesiredFeature{}, fmt.Errorf("encode feature identity: %w", err)
	}

	readable := meter.Slug
	name := meter.Name
	switch {
	case len(filters) == 0:
		readable += "_all"
	default:
		for dim, f := range filters {
			if f.Eq != nil {
				readable += "_" + sanitizeKeyPart(dim) + "_" + sanitizeKeyPart(*f.Eq)
			} else {
				readable += "_" + sanitizeKeyPart(dim) + "_other"
			}
		}
		name = fmt.Sprintf("%s [%s]", meter.Name, label)
	}

	return openmeter.DesiredFeature{
		Key:                         boundedKey(readable, "feature", string(identity)),
		Name:                        name,
		MeterSlug:                   meter.Slug,
		AdvancedMeterGroupByFilters: filters,
		Metadata:                    map[string]string{metadataMeterName: meter.Name},
	}, nil
}

// boundedKey returns a valid OpenMeter key: readable (already sanitized),
// suffixed with a short hash of identity, and truncated to fit the 64
// character limit. fallback replaces an empty readable part.
func boundedKey(readable, fallback, identity string) string {
	sum := sha256.Sum256([]byte(identity))
	suffix := hex.EncodeToString(sum[:])[:keyHashLen]
	if readable == "" {
		readable = fallback
	}
	maxPrefix := openMeterKeyMaxLen - len(suffix) - 1
	if len(readable) > maxPrefix {
		readable = strings.TrimRight(readable[:maxPrefix], "_")
	}
	return readable + "_" + suffix
}

// sanitizeKeyPart maps an arbitrary dimension or value string (which may
// carry dots, spaces, hyphens, or mixed case) onto a single OpenMeter-key
// safe segment. OpenMeter keys must match `^[a-z0-9]+(?:_[a-z0-9]+)*$`, so
// every run of characters outside [a-z0-9] collapses to one underscore,
// the input is lowercased, and surrounding underscore runs are dropped. The
// function never emits leading/trailing underscores, so joining sanitized
// segments with "_" always yields a valid key. It is not injective; keys
// that must be unique append a hash (see boundedKey).
func sanitizeKeyPart(s string) string {
	var b strings.Builder
	pendingUnderscore := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingUnderscore && b.Len() > 0 {
				b.WriteByte('_')
			}
			pendingUnderscore = false
			b.WriteRune(r)
		} else {
			pendingUnderscore = true
		}
	}
	return b.String()
}
