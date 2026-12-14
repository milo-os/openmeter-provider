// SPDX-License-Identifier: AGPL-3.0-only

package usagequery

import (
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

// cpuPricing prices compute.miloapis.com/cpu-hours with rates.
func cpuPricing(name string, rates ...billingv1alpha1.PricingRate) billingv1alpha1.ServicePricingSnapshot {
	return billingv1alpha1.ServicePricingSnapshot{
		Name: name,
		Spec: billingv1alpha1.ServicePricingSpec{
			ChargeType:  billingv1alpha1.ChargeTypeUsage,
			ServiceRef:  "compute.miloapis.com",
			Currency:    "USD",
			Metric:      "compute.miloapis.com/cpu-hours",
			PricingUnit: "vcpu-hour",
			Rates:       rates,
		},
	}
}

// freeThenRate gives the first 10 units free, then charges rate.
func freeThenRate(rate string) billingv1alpha1.PricingRate {
	return billingv1alpha1.PricingRate{Tiered: []billingv1alpha1.PricingTierBand{
		{UpTo: "10", Rate: "0"},
		{Rate: rate},
	}}
}

func publishedOffer(name string, pricings ...billingv1alpha1.ServicePricingSnapshot) *billingv1alpha1.Offer {
	return &billingv1alpha1.Offer{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: billingv1alpha1.OfferSpec{
			ChargeTypes:     []billingv1alpha1.ChargeType{billingv1alpha1.ChargeTypeUsage},
			LaunchStage:     billingv1alpha1.OfferLaunchStageGA,
			ServicePricings: pricings,
		},
	}
}

// pricedWorld is one account, acme-main, the cpu-hours meter and offers.
func pricedWorld(t *testing.T, offers ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objs := append([]client.Object{
		account("organization-acme", "acme-main"),
		meterDefinition("cpu-hours", billingv1alpha1.MeterAggregationSum, billingv1alpha1.PhasePublished, "region"),
	}, offers...)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// onePerHour answers every meter query with one unit for each hour in it,
// or two in us-east when the query is filtered to it.
func onePerHour(q openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
	perHour := 1.0
	if f, ok := q.Filters["region"]; ok && f.Eq != nil && *f.Eq == "us-east" {
		perHour = 2
	}
	return []openmeter.MeterQueryRow{{Value: perHour * q.To.Sub(q.From).Hours()}}, nil
}

// pricedQuery prices acme-main from start for a day, on offers split at
// the given hours.
func pricedQuery(offers []string, splitHours ...int) *usagev1alpha1.UsageQuery {
	dayEnd := start.Add(24 * time.Hour)
	bounds := []time.Time{start}
	for _, h := range splitHours {
		bounds = append(bounds, start.Add(time.Duration(h)*time.Hour))
	}
	bounds = append(bounds, dayEnd)
	var parts []usagev1alpha1.UsagePricingOffer
	for i, name := range offers {
		parts = append(parts, usagev1alpha1.UsagePricingOffer{
			Name: name, StartTime: metav1.NewTime(bounds[i]), EndTime: metav1.NewTime(bounds[i+1]),
		})
	}
	return &usagev1alpha1.UsageQuery{Spec: usagev1alpha1.UsageQuerySpec{
		StartTime:       metav1.NewTime(start),
		EndTime:         metav1.NewTime(dayEnd),
		BillingAccounts: []usagev1alpha1.BillingAccountReference{{Namespace: "organization-acme", Name: "acme-main"}},
		Pricing:         &usagev1alpha1.UsagePricing{Offers: parts},
	}}
}

func pricedREST(milo client.Reader, om *fakeOpenMeter) *REST {
	r := NewREST(milo, om)
	r.now = func() time.Time { return start.Add(30 * time.Hour) }
	return r
}

// lineSummary renders a line as "offer key from-to quantity amountBeforeDiscounts discount amount".
func lineSummary(l usagev1alpha1.PricedUsageLine) string {
	match := ""
	if l.Match != nil {
		match = "[" + l.Match.Dimension + "=" + l.Match.Value + "]"
	}
	return strings.Join([]string{
		l.Offer, l.ServiceKey + match,
		l.StartTime.UTC().Format("15:04") + "-" + l.EndTime.UTC().Format("15:04"),
		l.Quantity, l.Unit, l.AmountBeforeDiscounts, l.DiscountAmount, l.Amount, l.Currency,
	}, " ")
}

func TestCreate_Priced(t *testing.T) {
	oldOffer := publishedOffer("payg-v6", cpuPricing("cpu", freeThenRate("1")))
	newOffer := publishedOffer("payg-v7", cpuPricing("cpu", freeThenRate("2")))
	discounted := publishedOffer("discounted", func() billingv1alpha1.ServicePricingSnapshot {
		sp := cpuPricing("cpu-per-second", billingv1alpha1.PricingRate{Flat: "0.5"})
		sp.Spec.UnitConversion = &billingv1alpha1.UnitConversion{MeterUnitsPerPricingUnit: "2"}
		sp.Discount = &billingv1alpha1.Discount{Percentage: 10}
		return sp
	}())
	keyed := publishedOffer("keyed", func() billingv1alpha1.ServicePricingSnapshot {
		sp := cpuPricing("cpu-contract-v2", billingv1alpha1.PricingRate{Flat: "1"})
		sp.Key = "cpu"
		return sp
	}())
	byRegion := publishedOffer("by-region", cpuPricing("cpu-regional",
		billingv1alpha1.PricingRate{Match: &billingv1alpha1.DimensionMatch{Dimension: "region", Value: "us-east"}, Flat: "1"},
		billingv1alpha1.PricingRate{Flat: "3"},
	))

	tests := []struct {
		name       string
		query      *usagev1alpha1.UsageQuery
		tierStart  *time.Time
		want       []string
		wantErrMsg string
	}{
		{
			// 5 hours on the old Offer, all free; 19 on the new one, of
			// which 5 are still free because the tiers count from the
			// start of the period, not the change.
			name:  "an Offer change mid-period carries the tiers over",
			query: pricedQuery([]string{"payg-v6", "payg-v7"}, 5),
			want: []string{
				"payg-v6 cpu 00:00-05:00 5 vcpu-hour 0 0 0 USD",
				"payg-v7 cpu 05:00-00:00 19 vcpu-hour 28 0 28 USD",
			},
		},
		{
			// 6 hours before the period count towards the free 10.
			name:      "tiers counted from earlier",
			query:     pricedQuery([]string{"payg-v6"}),
			tierStart: func() *time.Time { t := start.Add(-6 * time.Hour); return &t }(),
			want:      []string{"payg-v6 cpu 00:00-00:00 24 vcpu-hour 20 0 20 USD"},
		},
		{
			// 24 metered units are 12 vcpu-hours at $0.50, less 10%.
			name:  "unit conversion and discount",
			query: pricedQuery([]string{"discounted"}),
			want:  []string{"discounted cpu-per-second 00:00-00:00 12 vcpu-hour 6 0.6 5.4 USD"},
		},
		{
			name:  "a rate per region",
			query: pricedQuery([]string{"by-region"}),
			want: []string{
				"by-region cpu-regional[region=us-east] 00:00-00:00 48 vcpu-hour 48 0 48 USD",
				"by-region cpu-regional 00:00-00:00 24 vcpu-hour 72 0 72 USD",
			},
		},
		{
			name:  "a line's own key",
			query: pricedQuery([]string{"keyed"}),
			want:  []string{"keyed cpu 00:00-00:00 24 vcpu-hour 24 0 24 USD"},
		},
		{
			name:       "an Offer that isn't published",
			query:      pricedQuery([]string{"missing"}),
			wantErrMsg: `could not read Offer "missing"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			om := &fakeOpenMeter{customers: everyCustomer(), query: onePerHour}
			r := pricedREST(pricedWorld(t, oldOffer, newOffer, discounted, keyed, byRegion), om)
			if tt.tierStart != nil {
				ts := metav1.NewTime(*tt.tierStart)
				tt.query.Spec.Pricing.TierStartTime = &ts
			}
			got, err := create(t, inParent("", ""), r, tt.query)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantErrMsg != "" {
				if len(got.Status.Lines) > 0 || !strings.Contains(got.Status.PricingError, tt.wantErrMsg) {
					t.Fatalf("lines %v, pricingError %q; want none and %q", got.Status.Lines, got.Status.PricingError, tt.wantErrMsg)
				}
				return
			}
			if got.Status.PricingError != "" {
				t.Fatalf("pricingError = %q", got.Status.PricingError)
			}
			var lines []string
			for _, l := range got.Status.Lines {
				lines = append(lines, lineSummary(l))
			}
			if strings.Join(lines, "\n") != strings.Join(tt.want, "\n") {
				t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(tt.want, "\n"))
			}
			if c := got.Status.UsageCompleteThrough; c == nil || !c.Time.Equal(start.Add(28*time.Hour)) {
				t.Errorf("usageCompleteThrough = %v, want 2 hours before now", c)
			}
		})
	}
}

func TestCreate_PricedAllOrNothing(t *testing.T) {
	failing := func(q openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
		if q.From.After(start) {
			return nil, errors.New("backend unavailable")
		}
		return onePerHour(q)
	}
	om := &fakeOpenMeter{customers: everyCustomer(), query: failing}
	r := pricedREST(pricedWorld(t,
		publishedOffer("payg-v6", cpuPricing("cpu", freeThenRate("1"))),
		publishedOffer("payg-v7", cpuPricing("cpu", freeThenRate("2"))),
	), om)
	got, err := create(t, inParent("", ""), r, pricedQuery([]string{"payg-v6", "payg-v7"}, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Lines) > 0 || !strings.Contains(got.Status.PricingError, "backend unavailable") {
		t.Errorf("lines %v, pricingError %q; want none, and the error", got.Status.Lines, got.Status.PricingError)
	}
}

func TestCreate_PricedWithoutCustomer(t *testing.T) {
	om := &fakeOpenMeter{customers: map[string]string{}, query: onePerHour}
	r := pricedREST(pricedWorld(t, publishedOffer("payg-v6", cpuPricing("cpu", freeThenRate("1")))), om)
	got, err := create(t, inParent("", ""), r, pricedQuery([]string{"payg-v6"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Lines) > 0 || got.Status.PricingError != "" || om.queryCount() > 0 {
		t.Errorf("lines %v, pricingError %q, %d queries; want no usage and no error", got.Status.Lines, got.Status.PricingError, om.queryCount())
	}
}

func TestCreate_PricedOnlyOnThePlatform(t *testing.T) {
	om := &fakeOpenMeter{customers: everyCustomer(), query: onePerHour}
	r := pricedREST(pricedWorld(t, publishedOffer("payg-v6", cpuPricing("cpu", freeThenRate("1")))), om)
	q := pricedQuery([]string{"payg-v6"})
	q.Spec.BillingAccounts[0].Namespace = ""
	_, err := create(t, inParent("Organization", "acme"), r, q)
	if !apierrors.IsForbidden(err) {
		t.Errorf("err = %v, want Forbidden", err)
	}
}
