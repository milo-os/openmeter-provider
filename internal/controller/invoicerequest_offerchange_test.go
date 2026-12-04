// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

const amendedOfferName = "acme-colo-amended"

var (
	// An amended contract: started on 12 November, billed on its own day,
	// amended in November, and changing plan at the end of the month.
	amendedStart    = time.Date(2026, time.November, 12, 0, 0, 0, 0, time.UTC)
	amendedChangeAt = time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)
	amendedNow      = time.Date(2026, time.December, 4, 10, 0, 0, 0, time.UTC)
)

// amendedOffer is the amended contract's Offer, cut down from the one that
// found the bug: the cross connect it had from the start, and fees the
// amendment added, billed monthly, quarterly and annually, in advance and
// in arrears.
func amendedOffer() *billingv1alpha1.Offer {
	recurring := func(name, display string, interval billingv1alpha1.ChargeInterval, amount, unit string, quantity int32) billingv1alpha1.ServicePricingSnapshot {
		return billingv1alpha1.ServicePricingSnapshot{Name: name, Quantity: quantity, BillingTiming: billingv1alpha1.BillingTimingInAdvance,
			Spec: billingv1alpha1.ServicePricingSpec{DisplayName: display, ChargeType: billingv1alpha1.ChargeTypeRecurring,
				Interval: interval, Amount: amount, PricingUnit: unit}}
	}
	crossConnect := recurring("cross-connect", "Cross connect", billingv1alpha1.ChargeIntervalMonthly, "300.00", "port", 1)
	rack := recurring("rack-space", "Rack space", billingv1alpha1.ChargeIntervalMonthly, "1800.00", "rack", 2)
	remoteHands := recurring("remote-hands", "Remote hands", billingv1alpha1.ChargeIntervalMonthly, "250.00", "hour", 4)
	remoteHands.BillingTiming = billingv1alpha1.BillingTimingInArrears
	ddos := recurring("ddos", "DDoS protection", billingv1alpha1.ChargeIntervalQuarterly, "2400.00", "", 1)
	support := recurring("enterprise-support", "Enterprise support", billingv1alpha1.ChargeIntervalAnnual, "18000.00", "", 1)
	support.Periods = 3
	// Its one month, from the contract's start, is over at the change.
	migration := recurring("migration", "Migration assistance", billingv1alpha1.ChargeIntervalMonthly, "500.00", "", 1)
	migration.Periods = 1
	return &billingv1alpha1.Offer{
		ObjectMeta: metav1.ObjectMeta{Name: amendedOfferName},
		Spec: billingv1alpha1.OfferSpec{
			LaunchStage: billingv1alpha1.OfferLaunchStageGA,
			ServicePricings: []billingv1alpha1.ServicePricingSnapshot{
				crossConnect, rack, remoteHands, ddos, support, migration,
				{Name: "cpu", Spec: billingv1alpha1.ServicePricingSpec{ChargeType: billingv1alpha1.ChargeTypeUsage}},
			},
		},
	}
}

// amendedEntitlement is the amended contract's entitlement, its change to
// amendedOffer recorded for changeAt, or with none when changeAt is zero.
func amendedEntitlement(changeAt time.Time) *billingv1alpha1.BillingEntitlement {
	be := testEntitlement(testBEName, amendedOfferName)
	be.Spec.Contract = &billingv1alpha1.BillingContract{StartsAt: metav1.NewTime(amendedStart)}
	be.Annotations = map[string]string{ContractStartedAnnotation: amendedStart.Format(time.RFC3339)}
	if !changeAt.IsZero() {
		be.Annotations[OfferChangeAtAnnotation] = changeAt.Format(time.RFC3339)
	}
	return be
}

// subscriptionLine is a pending line of the current subscription, invoiced
// at invoiceAt.
func subscriptionLine(name, total string, from, to, invoiceAt time.Time) om.InvoiceLine {
	line := flatLine(name, total, from, to)
	line.InvoiceAt = invoiceAt
	line.Subscription = &om.InvoiceLineSubscriptionReference{Subscription: om.IDResource{Id: "01OLDSUBSCRIPTION"}}
	return line
}

// queuedCrossConnect is the current subscription's cross connect for the
// month from the change, queued for that day's invoice.
func queuedCrossConnect() om.InvoiceLine {
	return subscriptionLine("Cross connect: 1 port × $300.00", "300", amendedChangeAt,
		time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC), amendedChangeAt)
}

func previewAmended(t *testing.T, omc *fakeInvoicingClient, objs ...client.Object) (*billingv1alpha1.InvoiceRequest, string) {
	t.Helper()
	return previewAmendedAt(t, amendedNow, omc, objs...)
}

// previewAmendedAt previews amendedOffer's account at now.
func previewAmendedAt(t *testing.T, now time.Time, omc *fakeInvoicingClient, objs ...client.Object) (*billingv1alpha1.InvoiceRequest, string) {
	t.Helper()
	objs = append(objs, usdAccount(), amendedOffer(), invoiceRequestObj(billingv1alpha1.InvoiceRequestModePreview))
	r := newInvoiceRequestReconciler(t, omc, objs...)
	r.Now = func() time.Time { return now }
	ir, err := reconcileInvoiceRequest(r)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if ir.Status.Phase != billingv1alpha1.InvoiceRequestPhaseSucceeded {
		t.Fatalf("phase = %q, want Succeeded (%+v)", ir.Status.Phase, ir.Status.Conditions)
	}
	c := apimeta.FindStatusCondition(ir.Status.Conditions, billingv1alpha1.InvoiceRequestConditionCompleted)
	if c == nil || c.Reason != billingv1alpha1.InvoiceRequestReasonSucceeded {
		t.Fatalf("Completed condition = %+v", c)
	}
	return ir, c.Message
}

type wantLine struct {
	description, amount string
	start, end          time.Time
}

func assertLines(t *testing.T, got []billingv1alpha1.InvoiceRequestLine, want []wantLine) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("lines = %+v, want %d", got, len(want))
	}
	for i, w := range want {
		l := got[i]
		if l.Description != w.description || l.Amount != w.amount {
			t.Errorf("line %d = %q %s, want %q %s", i, l.Description, l.Amount, w.description, w.amount)
		}
		if l.Period == nil || !l.Period.Start.Time.Equal(w.start) || !l.Period.End.Time.Equal(w.end.Add(-time.Second)) {
			t.Errorf("line %d (%s) period = %+v, want %s to %s", i, w.description, l.Period, w.start, w.end)
		}
	}
}

// An amended contract's next invoice is the one made when its new fees take
// effect: the new Offer's fees billed in advance from the change, not the
// current subscription's queued month, which ends with it.
func TestInvoiceRequest_PreviewAnAmendedContractsNextInvoice(t *testing.T) {
	jan12 := time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC)

	t.Run("the new Offer's fees billed in advance from the change", func(t *testing.T) {
		omc := &fakeInvoicingClient{upcoming: []om.InvoiceLine{queuedCrossConnect()}}
		ir, msg := previewAmended(t, omc, amendedEntitlement(amendedChangeAt))

		if msg != "Next invoice on Dec 12, 2026, when the contract's new fees take effect" {
			t.Errorf("message = %q", msg)
		}
		// The cross connect once, by the new Offer; the rack space it adds;
		// the quarter and the year to the contract's next quarterly and annual
		// billing dates, prorated: 62 of 92 days, and 335 of 365. Not remote
		// hands, billed in arrears on 12 January, nor the migration, whose
		// month is over.
		assertLines(t, ir.Status.Lines, []wantLine{
			{"Cross connect: 1 port × $300.00", "300.00", amendedChangeAt, jan12},
			{"Rack space: 2 rack × $1800.00", "3600.00", amendedChangeAt, jan12},
			{"DDoS protection", "1617.39", amendedChangeAt, time.Date(2027, time.February, 12, 0, 0, 0, 0, time.UTC)},
			{"Enterprise support", "16520.55", amendedChangeAt, time.Date(2027, time.November, 12, 0, 0, 0, 0, time.UTC)},
		})
		if ir.Status.Total != "22037.94" || ir.Status.CurrencyCode != "USD" {
			t.Errorf("total = %s %s, want USD 22037.94", ir.Status.CurrencyCode, ir.Status.Total)
		}
	})

	t.Run("what the current subscription bills up to the change, and added charges for that day", func(t *testing.T) {
		otherDay := time.Date(2027, time.January, 12, 0, 0, 0, 0, time.UTC)
		staffLine := func(name string, invoiceAt time.Time) om.InvoiceLine {
			line := flatLine(name, "450", invoiceAt, invoiceAt)
			line.InvoiceAt = invoiceAt
			return line
		}
		omc := &fakeInvoicingClient{upcoming: []om.InvoiceLine{
			queuedCrossConnect(),
			// The month ending at the change, in arrears.
			subscriptionLine("Power: 40 kW × $0.35", "14", amendedStart, amendedChangeAt, amendedChangeAt),
			// A quarter in arrears from 12 October, cut short at the change:
			// 61 of its 92 days.
			subscriptionLine("Hardware refresh reserve", "1500", time.Date(2026, time.October, 12, 0, 0, 0, 0, time.UTC), jan12, jan12),
			staffLine("Rack install", amendedChangeAt),
			staffLine("Site survey", otherDay),
		}}
		ir, msg := previewAmended(t, omc, amendedEntitlement(amendedChangeAt), heldCharge("held", amendedChangeAt))

		if msg != "Next invoice on Dec 12, 2026, when the contract's new fees take effect. "+
			"1 added charge due on another day is on a different invoice and not shown" {
			t.Errorf("message = %q", msg)
		}
		if len(ir.Status.Lines) != 8 {
			t.Fatalf("lines = %+v, want 8", ir.Status.Lines)
		}
		assertLines(t, ir.Status.Lines[:2], []wantLine{
			{"Power: 40 kW × $0.35", "14", amendedStart, amendedChangeAt},
			{"Hardware refresh reserve", "994.57", time.Date(2026, time.October, 12, 0, 0, 0, 0, time.UTC), amendedChangeAt},
		})
		if l := ir.Status.Lines[2]; l.Description != "Rack install" || l.Amount != "450" {
			t.Errorf("line 2 = %+v, want the charge on OpenMeter's invoice", l)
		}
		if l := ir.Status.Lines[3]; l.Description != "Cross connect: 1 port × $300.00" || !l.Period.Start.Time.Equal(amendedChangeAt) {
			t.Errorf("line 3 = %+v, want the new Offer's cross connect", l)
		}
		if l := ir.Status.Lines[7]; l.Description != "Cross-connect install" || l.Amount != "450.00" {
			t.Errorf("line 7 = %+v, want the held charge", l)
		}
		// 22037.94 + 14 + 994.57 + 450 + 450.
		if ir.Status.Total != "23946.51" {
			t.Errorf("total = %s, want 23946.51", ir.Status.Total)
		}
	})

	t.Run("a change after the next invoice leaves the preview as it was", func(t *testing.T) {
		// Waiting for the end of a quarter the current plan billed in advance.
		omc := &fakeInvoicingClient{upcoming: []om.InvoiceLine{queuedCrossConnect()}}
		ir, msg := previewAmended(t, omc, amendedEntitlement(time.Date(2027, time.February, 12, 0, 0, 0, 0, time.UTC)))

		if msg != "One-time and recurring charges waiting for later billing periods" {
			t.Errorf("message = %q", msg)
		}
		if ir.Status.Total != "300" || len(ir.Status.Lines) != 1 {
			t.Errorf("status = %+v, want the queued cross connect alone", ir.Status)
		}
	})

	t.Run("no change scheduled leaves the preview as it was", func(t *testing.T) {
		omc := &fakeInvoicingClient{upcoming: []om.InvoiceLine{queuedCrossConnect()}}
		ir, msg := previewAmended(t, omc, amendedEntitlement(time.Time{}))

		if msg != "One-time and recurring charges waiting for later billing periods" {
			t.Errorf("message = %q", msg)
		}
		if ir.Status.Total != "300" || len(ir.Status.Lines) != 1 {
			t.Errorf("status = %+v, want the queued cross connect alone", ir.Status)
		}
	})

	t.Run("a draft waiting to be issued is still shown", func(t *testing.T) {
		draftLines := []om.InvoiceLine{flatLine("Remote hands: 4 hour × $250.00", "1000", amendedStart, amendedChangeAt)}
		omc := &fakeInvoicingClient{
			draft:    &om.Invoice{Id: "01JDRAFT", Currency: "USD", Lines: &draftLines},
			upcoming: []om.InvoiceLine{queuedCrossConnect()},
		}
		ir, msg := previewAmended(t, omc, amendedEntitlement(amendedChangeAt))

		if msg != "Draft invoice 01JDRAFT, which OpenMeter issues and sends when its collection period ends" {
			t.Errorf("message = %q", msg)
		}
		if ir.Status.Total != "1000" || len(ir.Status.Lines) != 1 {
			t.Errorf("status = %+v, want the draft", ir.Status)
		}
	})
}

// A contract billed on the invoice day keeps its anchor through an
// amendment: its quarterly fees run to the next 1 January, April, July or
// October, and its annual ones to the next 1 January.
func TestInvoiceRequest_PreviewAnAmendedContractBilledOnTheInvoiceDay(t *testing.T) {
	feb1 := time.Date(2027, time.February, 1, 0, 0, 0, 0, time.UTC)
	be := amendedEntitlement(feb1)
	be.Spec.Contract.BillingDay = billingv1alpha1.ContractBillingDayInvoiceDay
	ir, _ := previewAmended(t, &fakeInvoicingClient{}, be)

	// 1 February to 1 April is 59 of the quarter's 90 days: 2400.00 × 59/90.
	// To 1 January is 334 of the year's 365. The migration's month, from 1
	// December, is over.
	mar1 := time.Date(2027, time.March, 1, 0, 0, 0, 0, time.UTC)
	assertLines(t, ir.Status.Lines, []wantLine{
		{"Cross connect: 1 port × $300.00", "300.00", feb1, mar1},
		{"Rack space: 2 rack × $1800.00", "3600.00", feb1, mar1},
		{"DDoS protection", "1573.33", feb1, time.Date(2027, time.April, 1, 0, 0, 0, 0, time.UTC)},
		{"Enterprise support", "16471.23", feb1, time.Date(2028, time.January, 1, 0, 0, 0, 0, time.UTC)},
	})
}

// Periods anchored at the end of a month keep the anchor's day wherever the
// month has it, and both ends of a period count from the anchor: the
// quarter of a contract anchored on 31 January is 31 January to 30 April,
// 89 days, not 30 January to 30 April.
func TestAnchoredPeriod(t *testing.T) {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	jan31, feb29 := date(2026, time.January, 31), date(2028, time.February, 29)
	for _, tt := range []struct {
		anchor, t time.Time
		interval  billingv1alpha1.ChargeInterval
		from, to  time.Time
	}{
		{jan31, date(2026, time.February, 10), billingv1alpha1.ChargeIntervalMonthly, jan31, date(2026, time.February, 28)},
		// A boundary starts the period after it.
		{jan31, date(2026, time.February, 28), billingv1alpha1.ChargeIntervalMonthly, date(2026, time.February, 28), date(2026, time.March, 31)},
		{jan31, date(2026, time.February, 28), billingv1alpha1.ChargeIntervalQuarterly, jan31, date(2026, time.April, 30)},
		{jan31, date(2026, time.May, 1), billingv1alpha1.ChargeIntervalQuarterly, date(2026, time.April, 30), date(2026, time.July, 31)},
		{jan31, date(2028, time.March, 1), billingv1alpha1.ChargeIntervalAnnual, date(2028, time.January, 31), date(2029, time.January, 31)},
		{feb29, date(2028, time.August, 29), billingv1alpha1.ChargeIntervalAnnual, feb29, date(2029, time.February, 28)},
		{feb29, date(2029, time.March, 1), billingv1alpha1.ChargeIntervalAnnual, date(2029, time.February, 28), date(2030, time.February, 28)},
		// Before the anchor, the periods leading up to it.
		{jan31, date(2025, time.December, 31), billingv1alpha1.ChargeIntervalMonthly, date(2025, time.December, 31), jan31},
		{jan31, date(2025, time.December, 30), billingv1alpha1.ChargeIntervalQuarterly, date(2025, time.October, 31), jan31},
	} {
		from, to := anchoredPeriod(tt.anchor, tt.t, tt.interval)
		if !from.Equal(tt.from) || !to.Equal(tt.to) {
			t.Errorf("anchoredPeriod(%s, %s, %s) = %s to %s, want %s to %s", tt.anchor.Format(time.DateOnly), tt.t.Format(time.DateOnly),
				tt.interval, from.Format(time.DateOnly), to.Format(time.DateOnly), tt.from.Format(time.DateOnly), tt.to.Format(time.DateOnly))
		}
	}
}

// An amended contract anchored at the end of a month prorates each fee by
// its own anchored period, not one stepped back from the period's end.
func TestInvoiceRequest_PreviewAnAmendmentAnchoredAtTheEndOfAMonth(t *testing.T) {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	anchoredAt := func(start, changeAt time.Time) *billingv1alpha1.BillingEntitlement {
		be := amendedEntitlement(changeAt)
		be.Spec.Contract.StartsAt = metav1.NewTime(start)
		be.Annotations[ContractStartedAnnotation] = start.Format(time.RFC3339)
		return be
	}

	t.Run("a quarter from 31 January is 89 days", func(t *testing.T) {
		feb28 := date(2026, time.February, 28)
		ir, _ := previewAmendedAt(t, date(2026, time.February, 20), &fakeInvoicingClient{},
			anchoredAt(date(2026, time.January, 31), feb28))

		// DDoS protection's quarter is 31 January to 30 April, 89 days, of
		// which 61 are from the change: 2400.00 × 61/89, not × 61/90
		// (1626.67). The year to 31 January is 337 of 365 days. The months
		// run to the 31st again once the month has one.
		assertLines(t, ir.Status.Lines, []wantLine{
			{"Cross connect: 1 port × $300.00", "300.00", feb28, date(2026, time.March, 31)},
			{"Rack space: 2 rack × $1800.00", "3600.00", feb28, date(2026, time.March, 31)},
			{"DDoS protection", "1644.94", feb28, date(2026, time.April, 30)},
			{"Enterprise support", "16619.18", feb28, date(2027, time.January, 31)},
		})
		if ir.Status.Total != "22164.12" {
			t.Errorf("total = %s, want 22164.12", ir.Status.Total)
		}
	})

	t.Run("a year from 29 February is 365 days", func(t *testing.T) {
		aug29 := date(2028, time.August, 29)
		ir, _ := previewAmendedAt(t, date(2028, time.August, 20), &fakeInvoicingClient{},
			anchoredAt(date(2028, time.February, 29), aug29))

		// Enterprise support's year is 29 February 2028 to 28 February 2029,
		// 365 days, of which 183 are from the change: 18000.00 × 183/365,
		// not × 183/366 (9000.00). The quarter from the change is whole.
		assertLines(t, ir.Status.Lines, []wantLine{
			{"Cross connect: 1 port × $300.00", "300.00", aug29, date(2028, time.September, 29)},
			{"Rack space: 2 rack × $1800.00", "3600.00", aug29, date(2028, time.September, 29)},
			{"DDoS protection", "2400.00", aug29, date(2028, time.November, 29)},
			{"Enterprise support", "9024.66", aug29, date(2029, time.February, 28)},
		})
	})
}

// A contract billed on its own day from the 31st is first invoiced for
// the month to the next month's last day, not to the 3rd of the month
// after.
func TestInvoiceRequest_PreviewAContractStartingOnThe31st(t *testing.T) {
	jan31 := time.Date(2027, time.January, 31, 0, 0, 0, 0, time.UTC)
	r := newInvoiceRequestReconciler(t, &fakeInvoicingClient{}, usdAccount(), contractOffer(), contractEntitlementFor(jan31),
		invoiceRequestObj(billingv1alpha1.InvoiceRequestModePreview))
	ir, err := reconcileInvoiceRequest(r)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	assertCompleted(t, ir, billingv1alpha1.InvoiceRequestPhaseSucceeded, billingv1alpha1.InvoiceRequestReasonSucceeded)
	if ir.Status.Total != "2400.00" || len(ir.Status.Lines) != 2 {
		t.Fatalf("status = %+v, want the setup fee and a whole month, 2400.00", ir.Status)
	}
	assertLines(t, ir.Status.Lines[1:], []wantLine{
		{"Dedicated server", "900.00", jan31, time.Date(2027, time.February, 28, 0, 0, 0, 0, time.UTC)},
	})
}
