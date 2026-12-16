// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"testing"
	"time"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// flatFeeKey is the rate card key of a fee whose pricing is on its Offer
// once.
func flatFeeKey(sp billingv1alpha1.ServicePricingSnapshot) string {
	return flatFeeKeys([]billingv1alpha1.ServicePricingSnapshot{sp})[0]
}

func monthlyFee(name, key, location string, quantity int32) billingv1alpha1.ServicePricingSnapshot {
	return billingv1alpha1.ServicePricingSnapshot{
		Name: name, Key: key, Location: location, Quantity: quantity, Spec: billingv1alpha1.ServicePricingSpec{
			ChargeType: billingv1alpha1.ChargeTypeRecurring, Interval: billingv1alpha1.ChargeIntervalMonthly,
			DisplayName: "Rack", Amount: "1000.00",
		},
	}
}

// One pricing on an Offer at two locations is two rate cards, each with its
// own amount and end.
func TestBuildOfferMapping_OnePricingAtTwoLocations(t *testing.T) {
	offer := baseOffer()
	dallas, chicago := monthlyFee("rack-v1", "rack-v1-dal-1", "dal-1", 2), monthlyFee("rack-v1", "rack-v1-chi-1", "chi-1", 1)
	dallas.Periods, chicago.Periods = 3, 6
	offer.Spec.ServicePricings = []billingv1alpha1.ServicePricingSnapshot{dallas, chicago}
	m := mustMapping(t, offer)

	first, firstPrice := mustFlatRateCard(t, m.Plan.Phases[0], 0)
	second, secondPrice := mustFlatRateCard(t, m.Plan.Phases[0], 1)
	if first.Key == second.Key || firstPrice.Amount != "2000.00" || secondPrice.Amount != "1000.00" {
		t.Errorf("rate cards %q for %s and %q for %s, want two keys, for 2000.00 and 1000.00", first.Key, firstPrice.Amount, second.Key, secondPrice.Amount)
	}
	start := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	ends, _ := feeEnds(offer, start, 0)
	if len(ends) != 2 || ends[0].ItemKey != first.Key || !ends[0].EndsAt.Equal(start.AddDate(0, 3, 0)) ||
		ends[1].ItemKey != second.Key || !ends[1].EndsAt.Equal(start.AddDate(0, 6, 0)) {
		t.Errorf("fee ends = %+v, want %s in 3 months and %s in 6", ends, first.Key, second.Key)
	}
}

// A fee that's on a subscription keeps its item: its key is still its
// pricing's name, even when staff gave the line a key or the same pricing
// is added again.
func TestFlatFeeKeys(t *testing.T) {
	before := boundedKey(sanitizeKeyPart("rack-v1"), "flat_fee", "rack-v1")
	one := monthlyFee("rack-v1", "rack", "", 1)
	if got := flatFeeKeys([]billingv1alpha1.ServicePricingSnapshot{one})[0]; got != before {
		t.Errorf("key = %q, want it unchanged, %q", got, before)
	}
	third := monthlyFee("rack-v1", "rack-third", "", 1)
	got := flatFeeKeys([]billingv1alpha1.ServicePricingSnapshot{one, third, monthlyFee("rack-v1", "", "chi-1", 1)})
	if got[0] != before || got[1] == before || got[2] == before || got[1] == got[2] {
		t.Errorf("keys = %v, want the first %q and the others their own", got, before)
	}
}

// A draft with one pricing at two locations previews both.
func TestInvoiceRequest_PreviewsADraftAtTwoLocations(t *testing.T) {
	objs := draftObjects()
	for _, o := range objs {
		if offer, ok := o.(*billingv1alpha1.Offer); ok {
			offer.Spec.ServicePricingRefs = []billingv1alpha1.ServicePricingRef{
				{Name: "draft-rack", Location: "dal-1", Quantity: 2}, {Name: "draft-rack", Location: "chi-1"},
			}
		}
	}
	r := newInvoiceRequestReconciler(t, &fakeInvoicingClient{}, append(objs, draftPreviewRequest(""))...)
	ir, err := reconcileInvoiceRequest(r)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// 20% off two racks and one, at 200 each.
	if len(ir.Status.Lines) != 2 || ir.Status.Lines[0].Amount != "320.00" || ir.Status.Lines[1].Amount != "160.00" || ir.Status.Total != "480.00" {
		t.Errorf("lines = %+v, total %s; want 320.00 and 160.00", ir.Status.Lines, ir.Status.Total)
	}
}
