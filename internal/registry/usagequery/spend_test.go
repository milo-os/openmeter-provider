// SPDX-License-Identifier: AGPL-3.0-only

package usagequery

import (
	"slices"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

func day(d, hour int) time.Time {
	return time.Date(2026, 10, d, hour, 0, 0, 0, time.UTC)
}

// spendEvent is usage as OpenMeter stores it.
type spendEvent struct {
	at       time.Time
	customer string
	project  string
	region   string
	value    float64
}

// usageFrom answers meter queries from events like OpenMeter: only the
// customers, time range and group-by filters asked for, one row per
// customer, window and combination of the requested group-by values.
func usageFrom(events []spendEvent) func(openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
	return func(q openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
		type key struct {
			customer string
			window   time.Time
			group    string
		}
		rows := map[key]*openmeter.MeterQueryRow{}
		var order []key
		for _, e := range events {
			if e.at.Before(q.From) || !e.at.Before(q.To) {
				continue
			}
			if len(q.CustomerIDs) > 0 && !slices.Contains(q.CustomerIDs, openmeter.CustomerID(e.customer)) {
				continue
			}
			dims := map[string]string{"project_name": e.project, "region": e.region}
			if !matchesFilters(q, dims) {
				continue
			}
			windowStart, windowEnd := q.From, q.To
			if q.WindowSize != nil {
				windowStart = q.From.Add(e.at.Sub(q.From).Truncate(24 * time.Hour))
				windowEnd = windowStart.Add(24 * time.Hour)
			}
			groupBy := map[string]string{}
			var group []string
			for _, k := range q.GroupBy {
				groupBy[k] = dims[k]
				group = append(group, dims[k])
			}
			k := key{e.customer, windowStart, strings.Join(group, "\x00")}
			row, ok := rows[k]
			if !ok {
				row = &openmeter.MeterQueryRow{WindowStart: windowStart, WindowEnd: windowEnd, CustomerID: openmeter.CustomerID(e.customer), GroupBy: groupBy}
				rows[k] = row
				order = append(order, k)
			}
			row.Value += e.value
		}
		var out []openmeter.MeterQueryRow
		for _, k := range order {
			out = append(out, *rows[k])
		}
		return out, nil
	}
}

func matchesFilters(q openmeter.MeterQuery, dims map[string]string) bool {
	for k, values := range q.FilterGroupBy {
		if !slices.Contains(values, dims[k]) {
			return false
		}
	}
	for k, f := range q.Filters {
		if !matches(f, dims[k]) {
			return false
		}
	}
	return true
}

func matches(f om.FilterString, v string) bool {
	switch {
	case f.Eq != nil:
		return v == *f.Eq
	case f.In != nil:
		return slices.Contains(*f.In, v)
	case f.Nin != nil:
		return !slices.Contains(*f.Nin, v)
	case f.And != nil:
		for _, sub := range *f.And {
			if !matches(sub, v) {
				return false
			}
		}
		return true
	}
	return true
}

// entitlement is the account's BillingEntitlement, on the Offers given as
// name and the time it started applying, in order.
func entitlement(namespace, accountName string, offers ...billingv1alpha1.OfferPeriod) *billingv1alpha1.BillingEntitlement {
	return &billingv1alpha1.BillingEntitlement{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: accountName},
		Spec: billingv1alpha1.BillingEntitlementSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: accountName},
			OfferRef:          billingv1alpha1.OfferReference{Name: offers[len(offers)-1].Name},
		},
		Status: billingv1alpha1.BillingEntitlementStatus{Offers: offers},
	}
}

func onOffer(name string, from time.Time) billingv1alpha1.OfferPeriod {
	return billingv1alpha1.OfferPeriod{Name: name, From: metav1.NewTime(from)}
}

// storagePricing prices compute.miloapis.com/peak-storage with rates.
func storagePricing(name string, rates ...billingv1alpha1.PricingRate) billingv1alpha1.ServicePricingSnapshot {
	sp := cpuPricing(name, rates...)
	sp.Spec.Metric = "compute.miloapis.com/peak-storage"
	sp.Spec.PricingUnit = "gb"
	return sp
}

func flat(rate string) billingv1alpha1.PricingRate {
	return billingv1alpha1.PricingRate{Flat: rate}
}

func discounted(sp billingv1alpha1.ServicePricingSnapshot, percent int32) billingv1alpha1.ServicePricingSnapshot {
	sp.Discount = &billingv1alpha1.Discount{Percentage: percent}
	return sp
}

func spendQuery(meters ...string) *usagev1alpha1.UsageQuery {
	q := baseQuery() // 2026-10-05 to 2026-10-07, daily
	q.Spec.Meters = meters
	q.Spec.IncludeSpend = true
	return q
}

func meterResult(t *testing.T, q *usagev1alpha1.UsageQuery, name string) usagev1alpha1.MeterUsage {
	t.Helper()
	for _, m := range q.Status.Meters {
		if m.MeterDefinition == name {
			return m
		}
	}
	t.Fatalf("no result for meter %s", name)
	return usagev1alpha1.MeterUsage{}
}

func wantSpend(t *testing.T, m usagev1alpha1.MeterUsage, amount, currency string) {
	t.Helper()
	if m.SpendError != "" {
		t.Fatalf("%s: spendError %q", m.MeterDefinition, m.SpendError)
	}
	if m.Spend == nil {
		t.Fatalf("%s: no spend, want %s %s", m.MeterDefinition, amount, currency)
	}
	if m.Spend.Amount != amount || m.Spend.Currency != currency {
		t.Errorf("%s: spend = %s %s, want %s %s", m.MeterDefinition, m.Spend.Amount, m.Spend.Currency, amount, currency)
	}
}

func TestSpend(t *testing.T) {
	payg := publishedOffer("payg", cpuPricing("cpu", flat("2")))
	tiered := publishedOffer("tiered", cpuPricing("cpu", billingv1alpha1.PricingRate{Tiered: []billingv1alpha1.PricingTierBand{
		{UpTo: "100", Rate: "1"}, {UpTo: "1000", Rate: "0.5"}, {Rate: "0.1"},
	}}))
	byRegion := publishedOffer("by-region", cpuPricing("cpu",
		billingv1alpha1.PricingRate{Match: &billingv1alpha1.DimensionMatch{Dimension: "region", Value: "us-east"}, Flat: "1"},
		flat("3"),
	))

	tests := []struct {
		name   string
		ctx    inParentCtx
		objs   []client.Object
		events []spendEvent
		want   string // amount in USD
	}{
		{
			name: "unit price",
			objs: []client.Object{payg, entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0)))},
			events: []spendEvent{
				{at: day(5, 3), customer: "01ACMEMAIN", value: 10},
				{at: day(6, 3), customer: "01ACMEMAIN", value: 5},
				{at: day(4, 3), customer: "01ACMEMAIN", value: 1000}, // before the range
			},
			want: "30",
		},
		{
			name: "tiers count from the start of the range",
			objs: []client.Object{tiered, entitlement("organization-acme", "acme-main", onOffer("tiered", day(1, 0)))},
			events: []spendEvent{
				{at: day(2, 0), customer: "01ACMEMAIN", value: 950}, // before the range
				{at: day(5, 3), customer: "01ACMEMAIN", value: 150},
			},
			want: "125", // 100 at 1 + 50 at 0.5
		},
		{
			name: "rates matched by dimension price only their usage",
			objs: []client.Object{byRegion, entitlement("organization-acme", "acme-main", onOffer("by-region", day(1, 0)))},
			events: []spendEvent{
				{at: day(5, 3), customer: "01ACMEMAIN", region: "us-east", value: 5},
				{at: day(5, 3), customer: "01ACMEMAIN", region: "eu-west", value: 6},
			},
			want: "23", // 5 at 1 + 6 at 3
		},
		{
			name: "every billing account of the organization adds up",
			objs: []client.Object{payg,
				entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0))),
				entitlement("organization-acme", "acme-eu", onOffer("payg", day(1, 0))),
			},
			events: []spendEvent{
				{at: day(5, 3), customer: "01ACMEMAIN", value: 4},
				{at: day(5, 3), customer: "01ACMEEU", value: 7},
				{at: day(5, 3), customer: "01GLOBEX", value: 100}, // another organization
			},
			want: "22",
		},
		{
			name: "an account with no entitlement adds nothing",
			objs: []client.Object{payg, entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0)))},
			events: []spendEvent{
				{at: day(5, 3), customer: "01ACMEMAIN", value: 4},
				{at: day(5, 3), customer: "01ACMEEU", value: 7},
			},
			want: "8",
		},
		{
			name: "a project query prices only that project's usage",
			ctx:  inParentCtx{"Project", "web"},
			objs: []client.Object{payg, entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0)))},
			events: []spendEvent{
				{at: day(5, 3), customer: "01ACMEMAIN", project: "web", value: 10},
				{at: day(5, 3), customer: "01ACMEMAIN", project: "api", value: 7},
			},
			want: "20",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(tt.events)}
			ctx := tt.ctx
			if ctx.kind == "" {
				ctx = inParentCtx{"Organization", "acme"}
			}
			got, err := create(t, inParent(ctx.kind, ctx.name), NewREST(worldWith(t, tt.objs...), omc), spendQuery("cpu-hours"))
			if err != nil {
				t.Fatal(err)
			}
			wantSpend(t, meterResult(t, got, "cpu-hours"), tt.want, "USD")
		})
	}
}

type inParentCtx struct{ kind, name string }

// TestSpend_AfterTheSwitch prices usage after billing switched the account,
// when OpenMeter has no subscription for it: from its Offer, as billing
// invoices it.
func TestSpend_AfterTheSwitch(t *testing.T) {
	be := entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0)))
	be.Annotations = map[string]string{"billing.miloapis.com/invoice-run-switch-date": "2026-10-04"}
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom([]spendEvent{
		{at: day(5, 3), customer: "01ACMEMAIN", value: 10},
		{at: day(6, 20), customer: "01ACMEMAIN", value: 5},
	})}
	got, err := create(t, inParent("Organization", "acme"),
		NewREST(worldWith(t, publishedOffer("payg", cpuPricing("cpu", flat("2"))), be), omc), spendQuery("cpu-hours"))
	if err != nil {
		t.Fatal(err)
	}
	wantSpend(t, meterResult(t, got, "cpu-hours"), "30", "USD")
}

// TestSpend_SplitAtTheOfferChange prices the usage before an Offer change
// with the Offer before it, and the usage from it with the next.
func TestSpend_SplitAtTheOfferChange(t *testing.T) {
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom([]spendEvent{
		{at: day(5, 3), customer: "01ACMEMAIN", value: 10},
		{at: day(6, 3), customer: "01ACMEMAIN", value: 5},
	})}
	milo := worldWith(t,
		publishedOffer("payg-v6", cpuPricing("cpu", flat("1"))),
		publishedOffer("payg-v7", cpuPricing("cpu", flat("2"))),
		entitlement("organization-acme", "acme-main", onOffer("payg-v6", day(1, 0)), onOffer("payg-v7", day(6, 0))),
	)
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), spendQuery("cpu-hours"))
	if err != nil {
		t.Fatal(err)
	}
	wantSpend(t, meterResult(t, got, "cpu-hours"), "20", "USD") // 10 at 1 + 5 at 2

	var priced []string
	for _, q := range omc.queries {
		if len(q.CustomerIDs) == 1 && q.WindowSize == nil && len(q.GroupBy) == 0 {
			priced = append(priced, q.From.Format("02T15")+"-"+q.To.Format("02T15"))
		}
	}
	slices.Sort(priced)
	if want := []string{"05T00-06T00", "06T00-07T00"}; !slices.Equal(priced, want) {
		t.Errorf("usage priced over %v, want %v", priced, want)
	}
}

// TestSpend_EqualsPricedLines: an account's spend is what a priced query
// gives for the same time range and Offers.
func TestSpend_EqualsPricedLines(t *testing.T) {
	events := []spendEvent{
		{at: day(5, 3), customer: "01ACMEMAIN", region: "us-east", value: 40},
		{at: day(5, 9), customer: "01ACMEMAIN", region: "eu-west", value: 15},
		{at: day(6, 3), customer: "01ACMEMAIN", region: "us-east", value: 120},
	}
	v6 := publishedOffer("payg-v6", discounted(cpuPricing("cpu", freeThenRate("1.5")), 20))
	v7 := publishedOffer("payg-v7", cpuPricing("cpu",
		billingv1alpha1.PricingRate{Match: &billingv1alpha1.DimensionMatch{Dimension: "region", Value: "us-east"}, Flat: "0.25"},
		flat("3"),
	))
	milo := worldWith(t, v6, v7,
		entitlement("organization-acme", "acme-main", onOffer("payg-v6", day(1, 0)), onOffer("payg-v7", day(5, 12))))

	q := spendQuery("cpu-hours")
	q.Spec.BillingAccounts = []usagev1alpha1.BillingAccountReference{{Namespace: "organization-acme", Name: "acme-main"}}
	spent, err := create(t, inParent("", ""), NewREST(milo, &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(events)}), q)
	if err != nil {
		t.Fatal(err)
	}

	priced := &usagev1alpha1.UsageQuery{Spec: usagev1alpha1.UsageQuerySpec{
		StartTime:       metav1.NewTime(day(5, 0)),
		EndTime:         metav1.NewTime(day(7, 0)),
		BillingAccounts: q.Spec.BillingAccounts,
		Pricing: &usagev1alpha1.UsagePricing{Offers: []usagev1alpha1.UsagePricingOffer{
			{Name: "payg-v6", StartTime: metav1.NewTime(day(5, 0)), EndTime: metav1.NewTime(day(5, 12))},
			{Name: "payg-v7", StartTime: metav1.NewTime(day(5, 12)), EndTime: metav1.NewTime(day(7, 0))},
		}},
	}}
	lines, err := create(t, inParent("", ""), NewREST(milo, &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(events)}), priced)
	if err != nil {
		t.Fatal(err)
	}
	if lines.Status.PricingError != "" || len(lines.Status.Lines) < 2 {
		t.Fatalf("priced lines %+v, error %q", lines.Status.Lines, lines.Status.PricingError)
	}
	var want openmeter.UsageCost
	for _, l := range lines.Status.Lines {
		cost, err := lineCost(l)
		if err != nil {
			t.Fatal(err)
		}
		want = want.Add(cost)
	}

	m := meterResult(t, spent, "cpu-hours")
	wantSpend := usagev1alpha1.UsageSpend{
		Amount: want.Amount.String(), AmountBeforeDiscounts: want.BeforeDiscounts.String(), DiscountAmount: want.Discount.String(), Currency: "USD",
	}
	if m.Spend == nil || *m.Spend != wantSpend || m.SpendError != "" {
		t.Errorf("spend = %+v, spendError %q; want the priced lines' %+v", m.Spend, m.SpendError, wantSpend)
	}
	if want.Discount.IsZero() {
		t.Error("the case should have a discount to compare")
	}
}

func TestOffersOver(t *testing.T) {
	history := []billingv1alpha1.OfferPeriod{onOffer("a", day(3, 0)), onOffer("b", day(5, 12)), onOffer("c", day(8, 0))}
	render := func(offers []usagev1alpha1.UsagePricingOffer) []string {
		var out []string
		for _, o := range offers {
			out = append(out, o.Name+" "+o.StartTime.UTC().Format("02T15")+"-"+o.EndTime.UTC().Format("02T15"))
		}
		return out
	}
	tests := []struct {
		start, end time.Time
		want       []string
	}{
		{day(5, 0), day(7, 0), []string{"a 05T00-05T12", "b 05T12-07T00"}},
		// The first Offer covers from the start, as billing reads it.
		{day(1, 0), day(4, 0), []string{"a 01T00-04T00"}},
		{day(9, 0), day(10, 0), []string{"c 09T00-10T00"}},
		{day(6, 0), day(9, 0), []string{"b 06T00-08T00", "c 08T00-09T00"}},
	}
	for _, tt := range tests {
		if got := render(offersOver(history, tt.start, tt.end)); !slices.Equal(got, tt.want) {
			t.Errorf("offersOver(%s, %s) = %v, want %v", tt.start, tt.end, got, tt.want)
		}
	}
	if got := offersOver(nil, day(1, 0), day(2, 0)); len(got) != 0 {
		t.Errorf("no history: %v", got)
	}
}

func TestSpend_MeterNoOfferPricesHasNone(t *testing.T) {
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(nil)}
	milo := worldWith(t, publishedOffer("payg", cpuPricing("cpu", flat("2"))),
		entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0))))
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), spendQuery("cpu-hours", "peak-storage"))
	if err != nil {
		t.Fatal(err)
	}
	// Priced, but no usage.
	wantSpend(t, meterResult(t, got, "cpu-hours"), "0", "USD")
	if m := meterResult(t, got, "peak-storage"); m.Spend != nil || m.SpendError != "" {
		t.Errorf("peak-storage is on no Offer: spend %+v, spendError %q", m.Spend, m.SpendError)
	}
}

func TestSpend_NoEntitlementHasNone(t *testing.T) {
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom([]spendEvent{{at: day(5, 3), customer: "01ACMEMAIN", value: 10}})}
	got, err := create(t, inParent("Organization", "acme"), NewREST(world(t), omc), spendQuery("cpu-hours"))
	if err != nil {
		t.Fatal(err)
	}
	if m := meterResult(t, got, "cpu-hours"); m.Spend != nil || m.SpendError != "" {
		t.Errorf("spend %+v, spendError %q; want none", m.Spend, m.SpendError)
	}
	if got.Status.Spend != nil || got.Status.SpendError != "" {
		t.Errorf("status.spend %+v, spendError %q; want none", got.Status.Spend, got.Status.SpendError)
	}
}

func TestSpend_DifferentCurrenciesIsAnError(t *testing.T) {
	euro := cpuPricing("cpu", flat("2"))
	euro.Spec.Currency = "EUR"
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(nil)}
	milo := worldWith(t,
		publishedOffer("payg", cpuPricing("cpu", flat("2"))),
		publishedOffer("payg-eur", euro),
		entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0))),
		entitlement("organization-acme", "acme-eu", onOffer("payg-eur", day(1, 0))),
	)
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), spendQuery("cpu-hours"))
	if err != nil {
		t.Fatal(err)
	}
	m := meterResult(t, got, "cpu-hours")
	if m.Spend != nil || !strings.Contains(m.SpendError, "EUR, USD") {
		t.Errorf("spend %+v, spendError %q; want an error naming both currencies", m.Spend, m.SpendError)
	}
}

func TestSpend_OfferUnreadableKeepsTheUsage(t *testing.T) {
	omc := &fakeOpenMeter{
		customers: everyCustomer(),
		query:     usageFrom([]spendEvent{{at: day(5, 3), customer: "01ACMEMAIN", value: 10}}),
	}
	milo := worldWith(t, entitlement("organization-acme", "acme-main", onOffer("gone", day(1, 0))))
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), spendQuery("cpu-hours"))
	if err != nil {
		t.Fatal(err)
	}
	m := meterResult(t, got, "cpu-hours")
	if m.Spend != nil || !strings.Contains(m.SpendError, `"gone"`) {
		t.Errorf("spend %+v, spendError %q", m.Spend, m.SpendError)
	}
	if m.Groupings[0].Series[0].Total != "10" {
		t.Errorf("usage = %+v, want it still returned", m.Groupings)
	}
	if got.Status.Spend != nil || !strings.Contains(got.Status.SpendError, "cpu-hours") {
		t.Errorf("status.spend %+v, spendError %q; want no total and the meter named", got.Status.Spend, got.Status.SpendError)
	}
}

func TestSpend_OnlyWhenAskedFor(t *testing.T) {
	omc := &fakeOpenMeter{customers: everyCustomer(), query: usageFrom(nil)}
	q := spendQuery("cpu-hours")
	q.Spec.IncludeSpend = false
	milo := worldWith(t, publishedOffer("payg", cpuPricing("cpu", flat("2"))),
		entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0))))
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), q)
	if err != nil {
		t.Fatal(err)
	}
	if m := meterResult(t, got, "cpu-hours"); m.Spend != nil {
		t.Errorf("spend %+v without includeSpend", m.Spend)
	}
	if got.Status.Spend != nil || got.Status.SpendError != "" {
		t.Errorf("status.spend %+v, spendError %q without includeSpend", got.Status.Spend, got.Status.SpendError)
	}
}

func TestTotalSpend(t *testing.T) {
	usd := func(amount string) *usagev1alpha1.UsageSpend {
		return &usagev1alpha1.UsageSpend{Amount: amount, Currency: "USD"}
	}
	discounted := func(amount, before, discount string) *usagev1alpha1.UsageSpend {
		return &usagev1alpha1.UsageSpend{Amount: amount, AmountBeforeDiscounts: before, DiscountAmount: discount, Currency: "USD"}
	}
	tests := []struct {
		name    string
		meters  []usagev1alpha1.MeterUsage
		want    *usagev1alpha1.UsageSpend
		wantErr string
	}{
		{
			name:   "adds up every meter",
			meters: []usagev1alpha1.MeterUsage{{MeterDefinition: "a", Spend: usd("5.5")}, {MeterDefinition: "b", Spend: usd("19")}},
			want:   usd("24.5"),
		},
		{
			name: "adds up the amounts before discounts and the discounts",
			meters: []usagev1alpha1.MeterUsage{
				{MeterDefinition: "a", Spend: discounted("0", "12", "12")},
				{MeterDefinition: "b", Spend: discounted("17", "20", "3")},
			},
			want: discounted("17", "32", "15"),
		},
		{
			name: "a meter without them leaves them out of the total",
			meters: []usagev1alpha1.MeterUsage{
				{MeterDefinition: "a", Spend: discounted("0", "12", "12")},
				{MeterDefinition: "b", Spend: usd("5")},
			},
			want: usd("5"),
		},
		{
			name:   "a meter no plan prices adds nothing",
			meters: []usagev1alpha1.MeterUsage{{MeterDefinition: "a", Spend: usd("5.5")}, {MeterDefinition: "b"}},
			want:   usd("5.5"),
		},
		{
			name:   "no meter priced, no total",
			meters: []usagev1alpha1.MeterUsage{{MeterDefinition: "a"}},
		},
		{
			name:    "a meter whose spend failed leaves the total out",
			meters:  []usagev1alpha1.MeterUsage{{MeterDefinition: "a", Spend: usd("5.5")}, {MeterDefinition: "b", SpendError: "boom"}},
			wantErr: "could not be read: b",
		},
		{
			name:    "a meter whose usage failed leaves the total out",
			meters:  []usagev1alpha1.MeterUsage{{MeterDefinition: "a", Spend: usd("5.5")}, {MeterDefinition: "b", Error: "not set up"}},
			wantErr: "could not be read: b",
		},
		{
			name: "different currencies leave the total out",
			meters: []usagev1alpha1.MeterUsage{
				{MeterDefinition: "a", Spend: usd("1")},
				{MeterDefinition: "b", Spend: &usagev1alpha1.UsageSpend{Amount: "1", Currency: "EUR"}},
			},
			wantErr: "EUR, USD",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, gotErr := totalSpend(tt.meters)
			if tt.wantErr != "" {
				if got != nil || !strings.Contains(gotErr, tt.wantErr) {
					t.Errorf("got %+v, %q; want no total and an error containing %q", got, gotErr, tt.wantErr)
				}
				return
			}
			if gotErr != "" {
				t.Fatalf("unexpected error %q", gotErr)
			}
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSpend_WithDiscounts(t *testing.T) {
	milo := worldWith(t,
		publishedOffer("payg",
			discounted(cpuPricing("cpu", flat("2")), 15),
			discounted(storagePricing("storage", flat("3")), 100)),
		entitlement("organization-acme", "acme-main", onOffer("payg", day(1, 0))))
	peakSlug := openmeter.MeterSlug("compute.miloapis.com/peak-storage")
	omc := &fakeOpenMeter{customers: everyCustomer()}
	omc.query = func(q openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
		value := 10.0 // cpu-hours: 10 * 2 = 20, net 15% discount = 17
		if q.Slug == peakSlug {
			value = 4 // peak-storage: 4 * 3 = 12, net 100% discount = 0
		}
		return []openmeter.MeterQueryRow{{WindowStart: q.From, WindowEnd: q.To, CustomerID: "01ACMEMAIN", GroupBy: map[string]string{}, Value: value}}, nil
	}
	got, err := create(t, inParent("Organization", "acme"), NewREST(milo, omc), spendQuery("cpu-hours", "peak-storage"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]usagev1alpha1.UsageSpend{
		"cpu-hours":    {Amount: "17", AmountBeforeDiscounts: "20", DiscountAmount: "3", Currency: "USD"},
		"peak-storage": {Amount: "0", AmountBeforeDiscounts: "12", DiscountAmount: "12", Currency: "USD"},
	}
	for meter, w := range want {
		m := meterResult(t, got, meter)
		if m.Spend == nil || *m.Spend != w || m.SpendError != "" {
			t.Errorf("%s: spend = %+v, spendError %q; want %+v", meter, m.Spend, m.SpendError, w)
		}
	}
	wantTotal := usagev1alpha1.UsageSpend{Amount: "17", AmountBeforeDiscounts: "32", DiscountAmount: "15", Currency: "USD"}
	if s := got.Status.Spend; s == nil || *s != wantTotal || got.Status.SpendError != "" {
		t.Errorf("status.spend = %+v, spendError %q; want %+v", s, got.Status.SpendError, wantTotal)
	}
}
