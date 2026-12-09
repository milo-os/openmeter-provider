// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/billing/api/usage/ledger"
	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/stripe"
)

var (
	detailIssuedAt = time.Date(2027, 2, 1, 1, 12, 0, 0, time.UTC)
	detailPeriod   = stripev1alpha1.StripeInvoiceLinePeriod{
		Start: metav1.NewTime(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)),
		End:   metav1.NewTime(time.Date(2027, 1, 31, 23, 59, 59, 0, time.UTC)),
	}
)

func flatPrice(t *testing.T) *om.RateCardUsageBasedPrice {
	t.Helper()
	var p om.RateCardUsageBasedPrice
	if err := p.FromFlatPriceWithPaymentTerm(om.FlatPriceWithPaymentTerm{Amount: "300"}); err != nil {
		t.Fatal(err)
	}
	return &p
}

func unitPrice(t *testing.T) *om.RateCardUsageBasedPrice {
	t.Helper()
	var p om.RateCardUsageBasedPrice
	if err := p.FromUnitPriceWithCommitments(om.UnitPriceWithCommitments{Amount: "10"}); err != nil {
		t.Fatal(err)
	}
	return &p
}

// detailOpenMeterInvoice is the OpenMeter invoice the invoice writer wrote
// to Stripe as in_1: a rack's fee, its power usage, and two staff charges.
// OpenMeter's total leaves out tax.
func detailOpenMeterInvoice(t *testing.T, status om.InvoiceStatus) om.Invoice {
	t.Helper()
	var apps om.BillingProfileAppsOrReference
	if err := apps.FromBillingProfileAppReferences(om.BillingProfileAppReferences{
		Invoicing: om.AppReference{Id: writerApp}, Payment: om.AppReference{Id: writerApp}, Tax: om.AppReference{Id: writerApp},
	}); err != nil {
		t.Fatal(err)
	}
	inv := inStripe(omInvoice("01INVOICE", status, "447.00"), "in_1")
	inv.Workflow = om.InvoiceWorkflowSettings{Apps: &apps}
	inv.Totals = om.InvoiceTotals{Amount: "480", DiscountsTotal: "33", Total: "447.00"}
	issued := detailIssuedAt.Add(time.Minute)
	inv.IssuedAt = &issued
	inv.Lines = &[]om.InvoiceLine{
		{Id: "01LINERACK", Name: "Rack", Status: om.InvoiceLineStatusValid, Period: writerPeriod,
			RateCard: &om.InvoiceUsageBasedRateCard{Price: flatPrice(t)}},
		{Id: "01LINEPOWER", Name: "Rack power", Status: om.InvoiceLineStatusValid, Period: writerPeriod,
			RateCard: &om.InvoiceUsageBasedRateCard{Price: unitPrice(t), FeatureKey: strp("rack_power")}},
		{Id: "01LINECHARGE", Name: "Remote hands", Status: om.InvoiceLineStatusValid, Period: writerPeriod, ManagedBy: om.InvoiceLineManagedByManual},
		{Id: "01LINEINSTALL", Name: "Installation", Status: om.InvoiceLineStatusValid, Period: writerPeriod, ManagedBy: om.InvoiceLineManagedByManual},
	}
	return inv
}

// detailStripeInvoice is the StripeInvoice for detailOpenMeterInvoice as
// the writer builds it and stripe-provider reports it once Stripe has
// finalized it: open, 8.25% sales tax, nothing paid.
func detailStripeInvoice() *stripev1alpha1.StripeInvoice {
	pricing := func(name string) stripev1alpha1.ServicePricingRef {
		return stripev1alpha1.ServicePricingRef{Namespace: billingv1alpha1.DefaultServicePricingNamespace, Name: name}
	}
	instant := metav1.NewTime(detailIssuedAt)
	finalized := metav1.NewTime(detailIssuedAt)
	return &stripev1alpha1.StripeInvoice{
		ObjectMeta: metav1.ObjectMeta{
			Name: stripeInvoiceNameFor("01INVOICE"), Namespace: "org-a",
			Labels: map[string]string{StripeInvoiceAccountLabel: "acme-account"},
		},
		Spec: stripev1alpha1.StripeInvoiceSpec{
			BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: "acme-account"},
			Purpose:           stripev1alpha1.StripeInvoicePurposeInvoice,
			Currency:          "USD",
			Finalize:          true,
			Source:            &stripev1alpha1.StripeInvoiceSource{System: stripev1alpha1.StripeInvoiceSourceOpenMeter, InvoiceID: "01INVOICE"},
			Lines: []stripev1alpha1.StripeInvoiceLine{
				{Key: "01DETAILFEE", Description: "Rack × 1", ServicePricingRef: pricing("rack-v1"),
					Quantity: "1", UnitAmount: "300", Amount: "300", Period: detailPeriod, DiscountPercent: "10",
					Tax:      &stripev1alpha1.StripeInvoiceLineTax{Code: "txcd_10000000"},
					Metadata: map[string]string{lineMetadataServicePricing: "rack-v1", lineMetadataOpenMeterLine: "01LINERACK"}},
				{Key: "01DETAILTIER", Description: "Rack power: tier 2", ServicePricingRef: pricing("rack-power-v1"),
					Quantity: "3", UnitAmount: "10", Amount: "30", Period: detailPeriod, DiscountPercent: "10",
					Metadata: map[string]string{lineMetadataServicePricing: "rack-power-v1", lineMetadataOpenMeterLine: "01LINEPOWER"}},
				{Key: "01LINECHARGE", Description: "Remote hands, January", ServicePricingRef: pricing("custom-charge"),
					Quantity: "2", UnitAmount: "50", Amount: "100.00", Note: "Ticket 42",
					Period: stripev1alpha1.StripeInvoiceLinePeriod{Start: instant, End: instant},
					Metadata: map[string]string{lineMetadataServicePricing: "custom-charge", lineMetadataOpenMeterLine: "01LINECHARGE",
						lineMetadataCharge: "org-a/remote-hands", "charge_uid": "charge-uid"}},
				{Key: "01LINEINSTALL", Description: "Installation", ServicePricingRef: pricing("installation-v1"),
					Quantity: "1", UnitAmount: "50", Amount: "50.00", Period: detailPeriod,
					Metadata: map[string]string{lineMetadataServicePricing: "installation-v1", lineMetadataOpenMeterLine: "01LINEINSTALL",
						lineMetadataCharge: "org-a/installation", "charge_uid": "install-uid"}},
			},
		},
		Status: stripev1alpha1.StripeInvoiceStatus{
			InvoiceID: "in_1", State: stripev1alpha1.StripeInvoiceStateOpen, Number: "ACME-1", FinalizedAt: &finalized,
			Subtotal: "480.00", Discount: "33.00", Tax: "36.88", Total: "483.88", StartingBalance: "0.00",
			AmountDue: "483.88", AmountPaid: "0.00", AmountRemaining: "483.88",
			Lines: []stripev1alpha1.StripeInvoiceLineStatus{
				// Stripe's amounts are before the discount.
				{Key: "01DETAILFEE", InvoiceItemID: "ii_fee", Amount: "300.00", Discount: "30.00", Tax: "22.28", TaxCode: "txcd_10000000"},
				{Key: "01DETAILTIER", InvoiceItemID: "ii_tier", Amount: "30.00", Discount: "3.00", Tax: "2.23", TaxCode: "txcd_10010001"},
				{Key: "01LINECHARGE", InvoiceItemID: "ii_charge", Amount: "100.00", Discount: "0.00", Tax: "8.25"},
				{Key: "01LINEINSTALL", InvoiceItemID: "ii_install", Amount: "50.00", Discount: "0.00", Tax: "4.12", TaxCode: "txcd_20030000"},
			},
			Taxes: []stripev1alpha1.StripeInvoiceTax{{
				Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "8.25",
				TaxableAmount: "447.00", Amount: "36.88", TaxabilityReason: "standard_rated",
			}},
		},
	}
}

// detailStripe is Stripe's own invoice in_1, as this provider lists it.
func detailStripe(status string) stripe.Invoice {
	inv := stripeInvoice("in_1", status, 48388)
	inv.Metadata = map[string]string{stripe.MetadataOpenMeterInvoiceID: "01INVOICE"}
	return inv
}

// detailHarness is an account on the invoice writer with one invoice the
// writer wrote, whose story a test tells one step at a time.
type detailHarness struct {
	t       *testing.T
	r       *BillingAccountReconciler
	k8s     client.Client
	account *billingv1alpha1.BillingAccount
	stripe  *fakeStripe
	rec     *timelineRecorder
}

func newDetailHarness(t *testing.T, objs ...client.Object) *detailHarness {
	t.Helper()
	objs = append(objs, detailStripeInvoice())
	r, k8s, account, fake := newStripeInvoiceSyncReconciler(t,
		[]om.Invoice{detailOpenMeterInvoice(t, om.InvoiceStatusIssued)}, []stripe.Invoice{detailStripe(stripe.InvoiceStatusOpen)}, objs...)
	r.InvoiceWriter = &InvoiceWriter{AppName: "Datum invoice writer", CustomChargePricing: "custom-charge", appID: writerApp}
	rec := &timelineRecorder{}
	r.Recorder = rec
	return &detailHarness{t: t, r: r, k8s: k8s, account: account, stripe: fake, rec: rec}
}

// step moves the invoice on: OpenMeter's status, what stripe-provider
// reports on the StripeInvoice, and Stripe's own invoice. Then it syncs
// three times, so anything recorded more than once shows.
func (h *detailHarness) step(status om.InvoiceStatus, inStripe stripe.Invoice, report func(*stripev1alpha1.StripeInvoiceStatus)) {
	h.t.Helper()
	h.r.OpenMeterClient = &invoiceListOpenMeterClient{invoices: []om.Invoice{detailOpenMeterInvoice(h.t, status)}}
	h.stripe.customers[testStripeCustomer] = []stripe.Invoice{inStripe}
	var si stripev1alpha1.StripeInvoice
	key := client.ObjectKey{Namespace: "org-a", Name: stripeInvoiceNameFor("01INVOICE")}
	if err := h.k8s.Get(context.Background(), key, &si); err != nil {
		h.t.Fatal(err)
	}
	if report != nil {
		report(&si.Status)
	}
	if err := h.k8s.Update(context.Background(), &si); err != nil {
		h.t.Fatal(err)
	}
	syncInvoices(h.t, h.r, h.account, 3)
}

func (h *detailHarness) invoice() billingv1alpha1.Invoice {
	h.t.Helper()
	obj, ok := listMiloInvoices(h.t, h.k8s)["01INVOICE"]
	if !ok {
		h.t.Fatal("the invoice wasn't projected")
	}
	return obj
}

func (h *detailHarness) wantEvents(want ...string) {
	h.t.Helper()
	if got := h.rec.reasons(); !slices.Equal(got, want) {
		h.t.Errorf("events = %v, want %v", got, want)
	}
}

// ledgerOf is billing's ledger for the one invoice, as the usage API server
// returns it: its entries as "Type amount".
func ledgerOf(obj billingv1alpha1.Invoice) (usagev1alpha1.BillingAccountLedgerStatus, []string) {
	status := ledger.Build(ledger.Account{Invoices: []billingv1alpha1.Invoice{obj}}, detailIssuedAt.AddDate(0, 2, 0))
	var entries []string
	for _, e := range status.Entries {
		entries = append(entries, string(e.Type)+" "+e.Amount)
	}
	return status, entries
}

func cardPayment(status stripev1alpha1.StripeInvoicePaymentStatus, at time.Time) stripev1alpha1.StripeInvoicePayment {
	return stripev1alpha1.StripeInvoicePayment{
		ID: "inpay_1", Status: status, Amount: "483.88", Time: metav1.NewTime(at),
		Method: &stripev1alpha1.StripeInvoicePaymentMethod{
			Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", StripePaymentMethodID: "pm_card",
		},
	}
}

// accountCard is the account's PaymentMethod card-main and the
// StripePaymentMethod behind it, pm_card. other-card is another account's.
func accountCard() []client.Object {
	method := func(name, account string) *billingv1alpha1.PaymentMethod {
		return &billingv1alpha1.PaymentMethod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "org-a"},
			Spec:       billingv1alpha1.PaymentMethodSpec{BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account}},
		}
	}
	stripeMethod := func(name, id string) *stripev1alpha1.StripePaymentMethod {
		return &stripev1alpha1.StripePaymentMethod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "org-a"},
			Spec:       stripev1alpha1.StripePaymentMethodSpec{PaymentMethodRef: stripev1alpha1.PaymentMethodLocalRef{Name: name}},
			Status:     stripev1alpha1.StripePaymentMethodStatus{StripeCustomerID: testStripeCustomer, StripePaymentMethodID: id},
		}
	}
	return []client.Object{
		method("card-main", "acme-account"), stripeMethod("card-main", "pm_card"),
		method("other-card", "another-account"), stripeMethod("other-card", "pm_other"),
	}
}

func paidInStripe() stripe.Invoice {
	inv := detailStripe(stripe.InvoiceStatusPaid)
	inv.AttemptCount = 1
	return inv
}

// A card invoice Stripe charges as it finalizes it: by the time OpenMeter
// reports it issued, it's paid.
func TestInvoiceDetail_CardInvoicePaidAtOnce(t *testing.T) {
	h := newDetailHarness(t, accountCard()...)
	paidAt := detailIssuedAt.Add(4 * time.Second)
	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "483.88", "0.00"
		s.PaidAt = &metav1.Time{Time: paidAt}
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, paidAt)}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentSucceeded)

	s := h.invoice().Status
	if s.Phase != billingv1alpha1.InvoicePhasePaid || s.IssuedAt == nil || !s.IssuedAt.Time.Equal(detailIssuedAt) || s.VoidedAt != nil || s.VoidReason != "" {
		t.Errorf("phase %s, issuedAt %v, voidedAt %v %q; want Paid, issued when Stripe finalized it", s.Phase, s.IssuedAt, s.VoidedAt, s.VoidReason)
	}
	// subtotal - discount + tax = total, all Stripe's: OpenMeter's 447.00
	// leaves the tax out.
	if s.Subtotal != "480.00" || s.Discount != "33.00" || s.Tax != "36.88" || s.Total != "483.88" || s.StartingBalance != "" {
		t.Errorf("subtotal/discount/tax/total/startingBalance = %s/%s/%s/%s/%q", s.Subtotal, s.Discount, s.Tax, s.Total, s.StartingBalance)
	}
	if s.AmountPaid != "483.88" || s.AmountDue != "0" {
		t.Errorf("paid/due = %s/%s", s.AmountPaid, s.AmountDue)
	}

	if len(s.Payments) != 1 {
		t.Fatalf("payments = %+v, want one", s.Payments)
	}
	p := s.Payments[0]
	if p.ID != "inpay_1" || p.Status != billingv1alpha1.InvoicePaymentStatusSucceeded || p.Amount != "483.88" ||
		!p.Time.Time.Equal(paidAt) || p.FailureReason != "" {
		t.Errorf("payment = %+v", p)
	}
	if m := p.Method; m == nil || m.Type != billingv1alpha1.InvoicePaymentMethodCard || m.Brand != "visa" || m.Last4 != "4242" ||
		m.PaymentMethodRef == nil || m.PaymentMethodRef.Name != "card-main" {
		t.Errorf("method = %+v, want the account's card-main", p.Method)
	}

	if len(s.Taxes) != 1 || s.Taxes[0] != (billingv1alpha1.InvoiceTax{
		Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "8.25",
		TaxableAmount: "447.00", Amount: "36.88", Reason: billingv1alpha1.InvoiceTaxReasonTaxed,
	}) {
		t.Errorf("taxes = %+v", s.Taxes)
	}

	ledgerStatus, entries := ledgerOf(h.invoice())
	if want := []string{"Invoice 483.88", "Payment -483.88"}; !slices.Equal(entries, want) || ledgerStatus.Balance != "0.00" || ledgerStatus.BalanceMismatch != "" {
		t.Errorf("ledger = %v, balance %s, mismatch %q; want %v", entries, ledgerStatus.Balance, ledgerStatus.BalanceMismatch, want)
	}
	if pay := ledgerStatus.Entries[1].Payment; pay == nil || pay.ID != "inpay_1" || pay.MethodType != "Card" || pay.Last4 != "4242" {
		t.Errorf("ledger payment = %+v", pay)
	}
	if h.stripe.attemptCalls != 0 {
		t.Errorf("read the payment attempt from Stripe %d times, want none", h.stripe.attemptCalls)
	}
}

// The lines are the StripeInvoice's spec lines with Stripe's amounts for
// each, and say what each bills.
func TestInvoiceDetail_Lines(t *testing.T) {
	h := newDetailHarness(t)
	h.step(om.InvoiceStatusIssued, detailStripe(stripe.InvoiceStatusOpen), nil)
	lines := h.invoice().Status.Lines
	if len(lines) != 4 {
		t.Fatalf("lines = %+v, want the StripeInvoice's four, in order", lines)
	}
	milo := func(name string) *billingv1alpha1.ChargeServicePricingRef {
		return &billingv1alpha1.ChargeServicePricingRef{Name: name, Namespace: "milo-system"}
	}

	fee := lines[0]
	// Stripe's 300.00 is before the 10% off; billing's amount is after it
	// and before tax.
	if fee.Key != "01DETAILFEE" || fee.Description != "Rack × 1" || fee.Amount != "270.00" || fee.Discount != "30.00" ||
		fee.Tax != "22.28" || fee.Quantity != "1" || fee.UnitAmount != "300" || fee.TaxCode != "txcd_10000000" {
		t.Errorf("fee line = %+v", fee)
	}
	if fee.Period == nil || !fee.Period.Start.Equal(&detailPeriod.Start) || !fee.Period.End.Equal(&detailPeriod.End) {
		t.Errorf("fee period = %+v", fee.Period)
	}
	if src := fee.Source; src == nil || src.Type != billingv1alpha1.InvoiceLineSourceFee || src.ChargeRef != nil ||
		src.ServicePricingRef == nil || *src.ServicePricingRef != *milo("rack-v1") {
		t.Errorf("fee source = %+v", fee.Source)
	}

	usage := lines[1]
	if usage.Amount != "27.00" || usage.Quantity != "3" || usage.UnitAmount != "10" || usage.TaxCode != "txcd_10010001" {
		t.Errorf("usage line = %+v", usage)
	}
	if src := usage.Source; src == nil || src.Type != billingv1alpha1.InvoiceLineSourceUsage ||
		src.ServicePricingRef == nil || *src.ServicePricingRef != *milo("rack-power-v1") {
		t.Errorf("usage source = %+v", usage.Source)
	}

	// A custom charge: no pricing of its own, no service period, and the
	// account's default tax code.
	custom := lines[2]
	if custom.Description != "Remote hands, January" || custom.Amount != "100.00" || custom.Period != nil || custom.TaxCode != "" {
		t.Errorf("custom charge line = %+v", custom)
	}
	if src := custom.Source; src == nil || src.Type != billingv1alpha1.InvoiceLineSourceCharge || src.ServicePricingRef != nil ||
		src.ChargeRef == nil || src.ChargeRef.Name != "remote-hands" {
		t.Errorf("custom charge source = %+v", custom.Source)
	}

	catalog := lines[3]
	if src := catalog.Source; src == nil || src.Type != billingv1alpha1.InvoiceLineSourceCharge ||
		src.ChargeRef == nil || src.ChargeRef.Name != "installation" ||
		src.ServicePricingRef == nil || *src.ServicePricingRef != *milo("installation-v1") {
		t.Errorf("catalog charge source = %+v", catalog.Source)
	}

	// The lines add up to what the invoice says: subtotal less discount.
	if sum, err := subtract("447.00", "0"); err != nil || sum != "447.00" {
		t.Fatal(err)
	}
	total := "0"
	for _, l := range lines {
		total, _ = subtract(total, "-"+l.Amount)
	}
	if total != "447.00" {
		t.Errorf("lines add up to %s, want subtotal less discount, 447.00", total)
	}
}

// An invoice on payment terms, paid by two bank transfers.
func TestInvoiceDetail_TermsInvoicePaidInTwoPartsByBankTransfer(t *testing.T) {
	h := newDetailHarness(t, accountCard()...)
	due := detailIssuedAt.AddDate(0, 0, 30)
	sent := detailStripe(stripe.InvoiceStatusOpen)
	sent.DueDate = &due
	// Sent, and waiting for funds: Stripe has a payment nothing was tried on.
	waiting := stripev1alpha1.StripeInvoicePayment{
		ID: "inpay_1", Status: stripev1alpha1.StripeInvoicePaymentStatusPending, Amount: "483.88", Time: metav1.NewTime(detailIssuedAt),
	}
	h.step(om.InvoiceStatusIssued, sent, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.DueDate = &metav1.Time{Time: due}
		s.Payments = []stripev1alpha1.StripeInvoicePayment{waiting}
	})
	if got := h.invoice().Status.Payments; len(got) != 1 || got[0].Status != billingv1alpha1.InvoicePaymentStatusPending || got[0].Method != nil {
		t.Errorf("payments while waiting = %+v, want one Pending with no method", got)
	}
	if _, entries := ledgerOf(h.invoice()); !slices.Equal(entries, []string{"Invoice 483.88"}) {
		t.Errorf("ledger while waiting = %v: a pending payment moves no money", entries)
	}

	transfer := func(id, amount string, at time.Time) stripev1alpha1.StripeInvoicePayment {
		return stripev1alpha1.StripeInvoicePayment{
			ID: id, Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: amount, Time: metav1.NewTime(at),
			Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodBankTransfer},
			// What the customer put on the transfer.
			Reference: "ACME " + id,
		}
	}
	first, second := detailIssuedAt.AddDate(0, 0, 10), detailIssuedAt.AddDate(0, 0, 20)

	part := sent
	part.AmountPaid, part.AmountRemaining = 20000, 28388
	h.step(om.InvoiceStatusIssued, part, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.AmountPaid, s.AmountRemaining = "200.00", "283.88"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{transfer("inpay_1", "200.00", first)}
	})
	if s := h.invoice().Status; s.Phase != billingv1alpha1.InvoicePhaseOpen || s.AmountPaid != "200.00" || s.AmountDue != "283.88" {
		t.Errorf("after the first part: phase %s, paid %s, due %s", s.Phase, s.AmountPaid, s.AmountDue)
	}
	status, entries := ledgerOf(h.invoice())
	if want := []string{"Invoice 483.88", "Payment -200.00"}; !slices.Equal(entries, want) || status.Balance != "283.88" || status.BalanceMismatch != "" {
		t.Errorf("ledger after the first part = %v, balance %s, mismatch %q", entries, status.Balance, status.BalanceMismatch)
	}

	h.step(om.InvoiceStatusPaid, detailStripe(stripe.InvoiceStatusPaid), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "483.88", "0.00"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{transfer("inpay_1", "200.00", first), transfer("inpay_2", "283.88", second)}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePartiallyPaid,
		billingv1alpha1.EventReasonInvoicePaymentSucceeded)

	s := h.invoice().Status
	if len(s.Payments) != 2 {
		t.Fatalf("payments = %+v, want two", s.Payments)
	}
	for i, want := range []struct {
		id, amount string
		at         time.Time
	}{{"inpay_1", "200.00", first}, {"inpay_2", "283.88", second}} {
		p := s.Payments[i]
		// Money the customer sent isn't one of their PaymentMethods.
		if p.ID != want.id || p.Amount != want.amount || !p.Time.Time.Equal(want.at) || p.Method == nil ||
			p.Method.Type != billingv1alpha1.InvoicePaymentMethodBankTransfer || p.Method.PaymentMethodRef != nil {
			t.Errorf("payment %d = %+v (method %+v)", i, p, p.Method)
		}
		// The reference finance matches to the bank statement.
		if p.Reference != "ACME "+want.id {
			t.Errorf("payment %d's reference = %q", i, p.Reference)
		}
	}
	status, entries = ledgerOf(h.invoice())
	if want := []string{"Invoice 483.88", "Payment -200.00", "Payment -283.88"}; !slices.Equal(entries, want) || status.Balance != "0.00" || status.Totals.Paid != "483.88" {
		t.Errorf("ledger = %v, balance %s, paid %s", entries, status.Balance, status.Totals.Paid)
	}
	if pay := status.Entries[2].Payment; pay == nil || pay.Reference != "ACME inpay_2" || pay.MethodType != "BankTransfer" {
		t.Errorf("ledger payment = %+v, want the transfer's reference", pay)
	}
	if h.stripe.attemptCalls != 0 {
		t.Errorf("read the payment attempt from Stripe %d times, want none", h.stripe.attemptCalls)
	}
}

// A charge that fails and then succeeds on the retry is one payment, as
// stripe-provider reports it: Failed, then Succeeded.
func TestInvoiceDetail_FailedThenSucceededCharge(t *testing.T) {
	h := newDetailHarness(t, accountCard()...)
	failedAt, paidAt := detailIssuedAt.Add(5*time.Second), detailIssuedAt.AddDate(0, 0, 3)
	failed := failedStripeInvoice("in_1")
	failed.Total, failed.AmountDue, failed.AmountRemaining = 48388, 48388, 48388
	failed.Metadata = map[string]string{stripe.MetadataOpenMeterInvoiceID: "01INVOICE"}
	h.step(om.InvoiceStatusIssued, failed, func(s *stripev1alpha1.StripeInvoiceStatus) {
		p := cardPayment(stripev1alpha1.StripeInvoicePaymentStatusFailed, failedAt)
		p.FailureReason = string(billingv1alpha1.DeclineReasonInsufficientFunds)
		s.Payments = []stripev1alpha1.StripeInvoicePayment{p}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentFailed)
	event := h.rec.last(billingv1alpha1.EventReasonInvoicePaymentFailed).annotations
	for key, want := range map[string]string{
		billingv1alpha1.EventAnnotationAmount:        "483.88",
		billingv1alpha1.EventAnnotationDeclineReason: string(billingv1alpha1.DeclineReasonInsufficientFunds),
		billingv1alpha1.EventAnnotationNextAttempt:   "2026-11-05T09:30:00Z",
	} {
		if event[key] != want {
			t.Errorf("failed event %s = %q, want %q", key, event[key], want)
		}
	}
	// The StripeInvoice said why, so Stripe wasn't asked.
	if h.stripe.attemptCalls != 0 {
		t.Errorf("read the payment attempt from Stripe %d times, want none", h.stripe.attemptCalls)
	}
	if got := h.invoice().Annotations[PaymentAttemptsReportedAnnotation]; got != "1" {
		t.Errorf("%s = %q, want 1", PaymentAttemptsReportedAnnotation, got)
	}
	p := h.invoice().Status.Payments
	if len(p) != 1 || p[0].Status != billingv1alpha1.InvoicePaymentStatusFailed ||
		p[0].FailureReason != billingv1alpha1.DeclineReasonInsufficientFunds || p[0].Method.PaymentMethodRef.Name != "card-main" {
		t.Errorf("payments = %+v, want the failed attempt on card-main", p)
	}
	if status, entries := ledgerOf(h.invoice()); !slices.Equal(entries, []string{"Invoice 483.88"}) || status.Balance != "483.88" {
		t.Errorf("ledger = %v: a failed payment moves no money", entries)
	}

	paid := paidInStripe()
	paid.AttemptCount = 2
	h.step(om.InvoiceStatusPaid, paid, func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "483.88", "0.00"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, paidAt)}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentFailed,
		billingv1alpha1.EventReasonInvoicePaymentSucceeded)
	p = h.invoice().Status.Payments
	if len(p) != 1 || p[0].ID != "inpay_1" || p[0].Status != billingv1alpha1.InvoicePaymentStatusSucceeded ||
		p[0].FailureReason != "" || !p[0].Time.Time.Equal(paidAt) {
		t.Errorf("payments = %+v, want the same payment, now Succeeded", p)
	}
	if _, entries := ledgerOf(h.invoice()); !slices.Equal(entries, []string{"Invoice 483.88", "Payment -483.88"}) {
		t.Errorf("ledger = %v", entries)
	}
	if h.stripe.attemptCalls != 0 {
		t.Errorf("read the payment attempt from Stripe %d times, want none", h.stripe.attemptCalls)
	}
}

// Each failed attempt is recorded once, whichever of Stripe's attempt count
// and stripe-provider's StripeInvoice this provider sees first, and an
// attempt the StripeInvoice can't describe is still read from Stripe.
func TestInvoiceDetail_FailedAttemptEvents(t *testing.T) {
	attempt := func(count int64) stripe.Invoice {
		inv := failedStripeInvoice("in_1")
		inv.Total, inv.AmountDue, inv.AmountRemaining, inv.AttemptCount = 48388, 48388, 48388, count
		inv.Metadata = map[string]string{stripe.MetadataOpenMeterInvoiceID: "01INVOICE"}
		return inv
	}
	failedPayment := func(at time.Time, reason billingv1alpha1.DeclineReason) func(*stripev1alpha1.StripeInvoiceStatus) {
		return func(s *stripev1alpha1.StripeInvoiceStatus) {
			p := cardPayment(stripev1alpha1.StripeInvoicePaymentStatusFailed, at)
			p.FailureReason = string(reason)
			s.Payments = []stripev1alpha1.StripeInvoicePayment{p}
		}
	}
	pending := func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusPending, detailIssuedAt)}
	}
	issued, failed, action := billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentFailed,
		billingv1alpha1.EventReasonInvoicePaymentActionRequired
	t1, t2 := detailIssuedAt.Add(5*time.Second), detailIssuedAt.AddDate(0, 0, 3)

	t.Run("two failures of the same payment are two events", func(t *testing.T) {
		h := newDetailHarness(t)
		h.step(om.InvoiceStatusIssued, attempt(1), failedPayment(t1, billingv1alpha1.DeclineReasonInsufficientFunds))
		h.step(om.InvoiceStatusIssued, attempt(2), failedPayment(t2, billingv1alpha1.DeclineReasonExpiredCard))
		h.wantEvents(issued, failed, failed)
		if got := h.rec.last(failed).annotations[billingv1alpha1.EventAnnotationDeclineReason]; got != string(billingv1alpha1.DeclineReasonExpiredCard) {
			t.Errorf("second failure's reason = %q, want the retry's", got)
		}
		if h.stripe.attemptCalls != 0 {
			t.Errorf("read the payment attempt from Stripe %d times, want none", h.stripe.attemptCalls)
		}
	})

	t.Run("the StripeInvoice catches up after Stripe counted the attempt", func(t *testing.T) {
		h := newDetailHarness(t)
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentRequiresPaymentMethod, DeclineCode: "insufficient_funds"}}
		// Stripe says one attempt; stripe-provider hasn't heard yet.
		h.step(om.InvoiceStatusIssued, attempt(1), pending)
		h.wantEvents(issued, failed)
		if h.stripe.attemptCalls != 1 {
			t.Errorf("read the payment attempt from Stripe %d times, want once", h.stripe.attemptCalls)
		}
		// Then it has: the failure was already recorded.
		h.step(om.InvoiceStatusIssued, attempt(1), failedPayment(t1, billingv1alpha1.DeclineReasonInsufficientFunds))
		h.wantEvents(issued, failed)
		if h.stripe.attemptCalls != 1 {
			t.Errorf("read the payment attempt from Stripe %d times, want once", h.stripe.attemptCalls)
		}
	})

	t.Run("the StripeInvoice is ahead of Stripe's attempt count", func(t *testing.T) {
		h := newDetailHarness(t)
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentRequiresPaymentMethod, DeclineCode: "insufficient_funds"}}
		// The failure is projected before the count that announces it.
		h.step(om.InvoiceStatusIssued, attempt(0), failedPayment(t1, billingv1alpha1.DeclineReasonInsufficientFunds))
		h.wantEvents(issued)
		h.step(om.InvoiceStatusIssued, attempt(1), nil)
		h.wantEvents(issued, failed)
	})

	t.Run("a retry that fails without a new charge is still recorded", func(t *testing.T) {
		h := newDetailHarness(t)
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentRequiresPaymentMethod, ErrorCode: "authentication_required"}}
		h.step(om.InvoiceStatusIssued, attempt(1), failedPayment(t1, billingv1alpha1.DeclineReasonAuthenticationRequired))
		// The same payment, time and reason: only Stripe's count says it
		// was tried again.
		h.step(om.InvoiceStatusIssued, attempt(2), nil)
		h.wantEvents(issued, failed, failed)
		if h.stripe.attemptCalls != 1 {
			t.Errorf("read the payment attempt from Stripe %d times, want once, for the retry", h.stripe.attemptCalls)
		}
	})

	t.Run("a payment waiting on the card holder is read from Stripe", func(t *testing.T) {
		h := newDetailHarness(t)
		// stripe-provider reports it Pending, like one still processing.
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentRequiresAction}}
		h.step(om.InvoiceStatusIssued, attempt(1), pending)
		h.wantEvents(issued, action)
	})

	t.Run("a payment still processing is looked at again", func(t *testing.T) {
		h := newDetailHarness(t)
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentProcessing}}
		h.step(om.InvoiceStatusIssued, attempt(1), pending)
		h.wantEvents(issued)
		h.step(om.InvoiceStatusIssued, attempt(1), failedPayment(t1, billingv1alpha1.DeclineReasonDeclined))
		h.wantEvents(issued, failed)
	})

	// An invoice an earlier version already reported a failure for gets its
	// payments for the first time: the failure isn't recorded again.
	t.Run("nothing is replayed when payments are first projected", func(t *testing.T) {
		h := newDetailHarness(t)
		h.stripe.attempts = map[string]*stripe.PaymentAttempt{"in_1": {Status: stripe.PaymentIntentRequiresPaymentMethod}}
		// As the earlier version saw it: the attempt, and no payments.
		h.step(om.InvoiceStatusIssued, attempt(1), nil)
		h.wantEvents(issued, failed)
		calls := h.stripe.attemptCalls
		h.step(om.InvoiceStatusIssued, attempt(1), failedPayment(t1, billingv1alpha1.DeclineReasonInsufficientFunds))
		h.wantEvents(issued, failed)
		if got := h.invoice().Status.Payments; len(got) != 1 || got[0].Status != billingv1alpha1.InvoicePaymentStatusFailed {
			t.Errorf("payments = %+v, want the failed one projected", got)
		}
		if h.stripe.attemptCalls != calls {
			t.Errorf("read the payment attempt again")
		}
	})
}

func TestInvoiceDetail_VoidedInvoice(t *testing.T) {
	h := newDetailHarness(t)
	h.step(om.InvoiceStatusIssued, detailStripe(stripe.InvoiceStatusOpen), nil)
	if s := h.invoice().Status; s.VoidedAt != nil || s.VoidReason != "" {
		t.Errorf("open invoice has voidedAt %v, voidReason %q", s.VoidedAt, s.VoidReason)
	}

	voidedAt := detailIssuedAt.AddDate(0, 0, 2)
	h.step(om.InvoiceStatusVoided, detailStripe(stripe.InvoiceStatusVoid), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.VoidedAt = stripev1alpha1.StripeInvoiceStateVoid, &metav1.Time{Time: voidedAt}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoiceVoided)
	s := h.invoice().Status
	if s.Phase != billingv1alpha1.InvoicePhaseVoid || s.VoidReason != billingv1alpha1.InvoiceVoidReasonVoided ||
		s.VoidedAt == nil || !s.VoidedAt.Time.Equal(voidedAt) || s.AmountDue != "0" {
		t.Errorf("phase %s, voidReason %q, voidedAt %v, due %s", s.Phase, s.VoidReason, s.VoidedAt, s.AmountDue)
	}
	status, entries := ledgerOf(h.invoice())
	if want := []string{"Invoice 483.88", "Void -483.88"}; !slices.Equal(entries, want) || status.Balance != "0.00" || !status.Entries[1].Time.Time.Equal(voidedAt) {
		t.Errorf("ledger = %v, balance %s", entries, status.Balance)
	}
}

func TestInvoiceDetail_UncollectibleInvoice(t *testing.T) {
	h := newDetailHarness(t)
	h.step(om.InvoiceStatusIssued, detailStripe(stripe.InvoiceStatusOpen), nil)

	writtenOffAt := detailIssuedAt.AddDate(0, 3, 0)
	h.step(om.InvoiceStatusUncollectible, detailStripe(stripe.InvoiceStatusUncollectible), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.MarkedUncollectibleAt = stripev1alpha1.StripeInvoiceStateUncollectible, &metav1.Time{Time: writtenOffAt}
	})
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoiceMarkedUncollectible)
	s := h.invoice().Status
	if s.Phase != billingv1alpha1.InvoicePhaseVoid || s.VoidReason != billingv1alpha1.InvoiceVoidReasonUncollectible ||
		s.VoidedAt == nil || !s.VoidedAt.Time.Equal(writtenOffAt) {
		t.Errorf("phase %s, voidReason %q, voidedAt %v", s.Phase, s.VoidReason, s.VoidedAt)
	}
	if _, entries := ledgerOf(h.invoice()); !slices.Equal(entries, []string{"Invoice 483.88", "WriteOff -483.88"}) {
		t.Errorf("ledger = %v", entries)
	}

	// Written off, then paid after all: it's no longer void.
	paidAt := writtenOffAt.AddDate(0, 0, 9)
	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State = stripev1alpha1.StripeInvoiceStatePaid
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, paidAt)}
	})
	if s := h.invoice().Status; s.VoidedAt != nil || s.VoidReason != "" {
		t.Errorf("paid invoice has voidedAt %v, voidReason %q", s.VoidedAt, s.VoidReason)
	}
}

// A paid invoice that's then credited, refunded and charged back. Each is
// copied from the StripeInvoice, and the ledger billing works out from the
// Invoice follows the money.
func TestInvoiceDetail_CreditNoteRefundAndDispute(t *testing.T) {
	h := newDetailHarness(t, accountCard()...)
	paidAt := detailIssuedAt.Add(4 * time.Second)
	paid := func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "483.88", "0.00"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, paidAt)}
	}
	h.step(om.InvoiceStatusPaid, paidInStripe(), paid)
	if s := h.invoice().Status; len(s.CreditNotes)+len(s.Refunds)+len(s.Disputes) != 0 {
		t.Errorf("a paid invoice has credit notes, refunds or disputes: %+v", s)
	}

	// Staff credit two days of downtime and Stripe refunds the card; then
	// they refund a duplicate charge without a credit note.
	creditedAt, refundedAt := metav1.NewTime(detailIssuedAt.AddDate(0, 0, 5)), metav1.NewTime(detailIssuedAt.AddDate(0, 0, 9))
	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		paid(s)
		s.CreditNotes = []stripev1alpha1.StripeInvoiceCreditNote{{
			ID: "cn_1", Number: "ACME-1-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "32.48",
			IssuedAt: creditedAt, Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory, Memo: "Two days of downtime",
		}}
		s.Refunds = []stripev1alpha1.StripeInvoiceRefund{
			{ID: "re_1", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "32.48", Time: creditedAt,
				PaymentID: "inpay_1", CreditNoteID: "cn_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory},
			{ID: "re_2", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "10.00", Time: refundedAt,
				PaymentID: "inpay_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonDuplicate},
		}
	})
	s := h.invoice().Status
	// Semantic: times come back from the API server in another location.
	if !equality.Semantic.DeepEqual(s.CreditNotes, []billingv1alpha1.InvoiceCreditNote{{
		ID: "cn_1", Number: "ACME-1-CN-01", Status: billingv1alpha1.InvoiceCreditNoteStatusIssued, Amount: "32.48",
		IssuedAt: creditedAt, Reason: billingv1alpha1.InvoiceCreditReasonProductUnsatisfactory, Memo: "Two days of downtime",
	}}) {
		t.Errorf("credit notes = %+v", s.CreditNotes)
	}
	if want := []billingv1alpha1.InvoiceRefund{
		{ID: "re_1", Status: billingv1alpha1.InvoiceRefundStatusSucceeded, Amount: "32.48", Time: creditedAt,
			PaymentID: "inpay_1", CreditNoteID: "cn_1", Reason: billingv1alpha1.InvoiceCreditReasonProductUnsatisfactory},
		{ID: "re_2", Status: billingv1alpha1.InvoiceRefundStatusSucceeded, Amount: "10.00", Time: refundedAt,
			PaymentID: "inpay_1", Reason: billingv1alpha1.InvoiceCreditReasonDuplicate},
	}; !equality.Semantic.DeepEqual(s.Refunds, want) {
		t.Errorf("refunds = %+v", s.Refunds)
	}
	// Stripe still has the invoice paid in full, and so does the Invoice.
	if s.Phase != billingv1alpha1.InvoicePhasePaid || s.AmountPaid != "483.88" {
		t.Errorf("phase %s, paid %s", s.Phase, s.AmountPaid)
	}
	status, entries := ledgerOf(h.invoice())
	if want := []string{
		"Invoice 483.88", "Payment -483.88",
		"CreditNote -32.48", "Refund 32.48",
		"Refund 10.00", "RefundCredit -10.00",
	}; !slices.Equal(entries, want) || status.Balance != "0.00" || status.BalanceMismatch != "" {
		t.Errorf("ledger = %v, balance %s, mismatch %q; want %v", entries, status.Balance, status.BalanceMismatch, want)
	}

	// The card holder's bank opens a chargeback for the rest, and it's lost.
	openedAt, closedAt := metav1.NewTime(detailIssuedAt.AddDate(0, 1, 0)), metav1.NewTime(detailIssuedAt.AddDate(0, 2, 0))
	dispute := stripev1alpha1.StripeInvoiceDispute{
		ID: "dp_1", Status: stripev1alpha1.StripeInvoiceDisputeStatusOpen, Amount: "441.40", OpenedAt: openedAt,
		PaymentID: "inpay_1", Reason: "product_not_received",
	}
	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.Disputes = []stripev1alpha1.StripeInvoiceDispute{dispute}
	})
	if d := h.invoice().Status.Disputes; !equality.Semantic.DeepEqual(d, []billingv1alpha1.InvoiceDispute{{
		ID: "dp_1", Status: billingv1alpha1.InvoiceDisputeStatusOpen, Amount: "441.40", OpenedAt: openedAt,
		PaymentID: "inpay_1", Reason: "product_not_received",
	}}) {
		t.Errorf("disputes = %+v", d)
	}
	// Open: the money is back on what's owed, and counted as owed.
	if status, _ := ledgerOf(h.invoice()); status.Balance != "441.40" || status.BalanceMismatch != "" {
		t.Errorf("ledger with an open chargeback: balance %s, mismatch %q", status.Balance, status.BalanceMismatch)
	}

	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		dispute.Status, dispute.ClosedAt = stripev1alpha1.StripeInvoiceDisputeStatusLost, &closedAt
		s.Disputes = []stripev1alpha1.StripeInvoiceDispute{dispute}
	})
	if d := h.invoice().Status.Disputes; len(d) != 1 || d[0].Status != billingv1alpha1.InvoiceDisputeStatusLost ||
		d[0].ClosedAt == nil || !d[0].ClosedAt.Equal(&closedAt) {
		t.Errorf("disputes = %+v, want it lost", d)
	}
	status, entries = ledgerOf(h.invoice())
	if got := entries[len(entries)-2:]; !slices.Equal(got, []string{"Dispute 441.40", "DisputeLost -441.40"}) || status.Balance != "0.00" {
		t.Errorf("ledger ends %v with balance %s", got, status.Balance)
	}
	// None of this is an event of its own, and nothing is replayed.
	h.wantEvents(billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentSucceeded)
}

// A credit note settled outside Stripe, such as a refund made by bank
// transfer. stripe-provider reports that part as a refund named after the
// credit note, and it has to reach the Invoice as billing's rule has it: a
// Succeeded refund with the credit note's id and no payment. Without it the
// ledger would show credit the account doesn't hold.
func TestInvoiceDetail_CreditNoteSettledOutOfBand(t *testing.T) {
	h := newDetailHarness(t, accountCard()...)
	paidAt := detailIssuedAt.Add(4 * time.Second)
	creditedAt := metav1.NewTime(detailIssuedAt.AddDate(0, 0, 5))
	h.step(om.InvoiceStatusPaid, paidInStripe(), func(s *stripev1alpha1.StripeInvoiceStatus) {
		s.State, s.AmountPaid, s.AmountRemaining = stripev1alpha1.StripeInvoiceStatePaid, "483.88", "0.00"
		s.Payments = []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, paidAt)}
		s.CreditNotes = []stripev1alpha1.StripeInvoiceCreditNote{{
			ID: "cn_1", Number: "ACME-1-CN-01", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "40.00",
			IssuedAt: creditedAt, Reason: stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer,
		}}
		// As stripe-provider lists a credit note's out_of_band_amount.
		s.Refunds = []stripev1alpha1.StripeInvoiceRefund{{
			ID: "cn_1-out-of-band", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "40.00", Time: creditedAt,
			CreditNoteID: "cn_1", Reason: stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer,
		}}
	})

	s := h.invoice().Status
	if len(s.Refunds) != 1 {
		t.Fatalf("refunds = %+v, want the out-of-band one", s.Refunds)
	}
	r := s.Refunds[0]
	if r.ID != "cn_1-out-of-band" || r.Status != billingv1alpha1.InvoiceRefundStatusSucceeded || r.Amount != "40.00" ||
		r.CreditNoteID != "cn_1" || r.PaymentID != "" || !r.Time.Equal(&creditedAt) {
		t.Errorf("refund = %+v, want Succeeded, creditNoteId cn_1 and no paymentId", r)
	}
	// The credit note it names is on the invoice too.
	if len(s.CreditNotes) != 1 || s.CreditNotes[0].ID != r.CreditNoteID || s.CreditNotes[0].Amount != "40.00" {
		t.Errorf("credit notes = %+v", s.CreditNotes)
	}

	// The credit note takes 40.00 off and the refund puts it back: the
	// money left, so the account holds no credit.
	status, entries := ledgerOf(h.invoice())
	if want := []string{"Invoice 483.88", "Payment -483.88", "CreditNote -40.00", "Refund 40.00"}; !slices.Equal(entries, want) ||
		status.Balance != "0.00" || status.BalanceMismatch != "" {
		t.Errorf("ledger = %v, balance %s, mismatch %q; want %v", entries, status.Balance, status.BalanceMismatch, want)
	}
	// Because it names its credit note, the ledger doesn't take it off the
	// invoice a second time, as it does for a refund made on its own.
	if src := status.Entries[3].Source; src == nil || src.ID != "cn_1-out-of-band" || src.PaymentID != "" {
		t.Errorf("refund entry's source = %+v", src)
	}
}

// What billing's schema would refuse is left out or left off, so one bad
// entry can't stop the invoice's status being written.
func TestInvoiceCreditNotesRefundsAndDisputes(t *testing.T) {
	at := metav1.NewTime(detailIssuedAt)
	voided := metav1.NewTime(detailIssuedAt.AddDate(0, 0, 1))

	notes := invoiceCreditNotes([]stripev1alpha1.StripeInvoiceCreditNote{
		{ID: "cn_void", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusVoid, Amount: "5.00", IssuedAt: at, VoidedAt: &voided,
			Reason: "a_reason_billing_lacks", Number: strings.Repeat("9", 65), Memo: strings.Repeat("m", 600)},
		{ID: "cn_plain", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "1.00", IssuedAt: at},
		{ID: "cn_draft", Status: "Draft", Amount: "1.00", IssuedAt: at},
		{ID: "cn_negative", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "-1.00", IssuedAt: at},
		{ID: "cn_undated", Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "1.00"},
		{Status: stripev1alpha1.StripeInvoiceCreditNoteStatusIssued, Amount: "1.00", IssuedAt: at},
	})
	if len(notes) != 2 {
		t.Fatalf("credit notes = %+v, want the voided and the plain one", notes)
	}
	if n := notes[0]; n.Status != billingv1alpha1.InvoiceCreditNoteStatusVoid || n.VoidedAt == nil || !n.VoidedAt.Equal(&voided) ||
		n.Reason != billingv1alpha1.InvoiceCreditReasonOther || n.Number != "" || len(n.Memo) != 500 {
		t.Errorf("voided credit note = %+v", n)
	}
	if n := notes[1]; n.Reason != "" || n.VoidedAt != nil {
		t.Errorf("plain credit note = %+v, want no reason and no void", n)
	}

	refunds := invoiceRefunds([]stripev1alpha1.StripeInvoiceRefund{
		// A credit note settled outside Stripe, as stripe-provider lists it.
		{ID: "cn_1-out-of-band", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "7.00", Time: at, CreditNoteID: "cn_1"},
		{ID: "re_pending", Status: stripev1alpha1.StripeInvoiceRefundStatusPending, Amount: "3.00", Time: at, PaymentID: "inpay_1"},
		{ID: "re_failed", Status: stripev1alpha1.StripeInvoiceRefundStatusFailed, Amount: "3.00", Time: at},
		{ID: "re_canceled", Status: stripev1alpha1.StripeInvoiceRefundStatusCanceled, Amount: "3.00", Time: at},
		{ID: "re_odd", Status: "RequiresAction", Amount: "3.00", Time: at},
		{ID: "re_bad", Status: stripev1alpha1.StripeInvoiceRefundStatusSucceeded, Amount: "three", Time: at},
	})
	if len(refunds) != 4 || refunds[0].CreditNoteID != "cn_1" || refunds[0].PaymentID != "" ||
		refunds[1].Status != billingv1alpha1.InvoiceRefundStatusPending || refunds[2].Status != billingv1alpha1.InvoiceRefundStatusFailed ||
		refunds[3].Status != billingv1alpha1.InvoiceRefundStatusCanceled {
		t.Errorf("refunds = %+v", refunds)
	}

	var many []stripev1alpha1.StripeInvoiceDispute
	for _, status := range []stripev1alpha1.StripeInvoiceDisputeStatus{
		stripev1alpha1.StripeInvoiceDisputeStatusInquiry, stripev1alpha1.StripeInvoiceDisputeStatusOpen,
		stripev1alpha1.StripeInvoiceDisputeStatusWon, stripev1alpha1.StripeInvoiceDisputeStatusLost, "Prevented",
	} {
		many = append(many, stripev1alpha1.StripeInvoiceDispute{
			ID: "dp_" + string(status), Status: status, Amount: "9.00", OpenedAt: at, Reason: strings.Repeat("r", 80),
		})
	}
	disputes := invoiceDisputes(many)
	if len(disputes) != 4 || disputes[0].Status != billingv1alpha1.InvoiceDisputeStatusInquiry ||
		disputes[3].Status != billingv1alpha1.InvoiceDisputeStatusLost || len(disputes[0].Reason) != 64 || disputes[0].ClosedAt != nil {
		t.Errorf("disputes = %+v", disputes)
	}

	// Each list keeps its newest when stripe-provider has more than the
	// Invoice takes.
	for range 25 {
		many = append(many, stripev1alpha1.StripeInvoiceDispute{ID: "dp_more", Status: stripev1alpha1.StripeInvoiceDisputeStatusOpen, Amount: "1.00", OpenedAt: at})
	}
	if got := invoiceDisputes(many); len(got) != maxInvoiceDisputes || got[0].ID != "dp_more" {
		t.Errorf("kept %d disputes starting with %s, want the newest %d", len(got), got[0].ID, maxInvoiceDisputes)
	}
}

// Tax that's charged, reverse-charged and not collected: the reason is what
// makes a zero worth reading.
func TestInvoiceTaxes(t *testing.T) {
	got := invoiceTaxes([]stripev1alpha1.StripeInvoiceTax{
		{Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "8.25", TaxableAmount: "447.00", Amount: "36.88", TaxabilityReason: "standard_rated"},
		// stripe-provider gives the rate Stripe applied: 0 where nothing was
		// charged, whatever the jurisdiction's own.
		{Name: "VAT", Jurisdiction: "Germany", Country: "DE", Rate: "0", TaxableAmount: "447.00", Amount: "0.00", TaxabilityReason: "reverse_charge"},
		{Name: "Sales Tax", Jurisdiction: "Texas", Country: "us", State: "TX", Rate: "0", TaxableAmount: "447.00", Amount: "0.00", TaxabilityReason: "not_collecting"},
		// A flat-amount tax has no rate, and one Stripe gives no reason for
		// gets none.
		{Name: "Retail Delivery Fee", Jurisdiction: "Colorado", Country: "US", State: "CO", Amount: "0.28"},
		// A value billing's schema would refuse is left off, not written.
		{Name: strings.Repeat("n", 200), Country: "USA", State: "far-too-long", Rate: "8.25%", TaxableAmount: "n/a", Amount: "1.00", TaxabilityReason: "something_new"},
		// No usable amount: left out.
		{Name: "Broken", Amount: ""},
	})
	want := []billingv1alpha1.InvoiceTax{
		{Name: "Sales Tax", Jurisdiction: "California", Country: "US", State: "CA", Rate: "8.25", TaxableAmount: "447.00", Amount: "36.88", Reason: billingv1alpha1.InvoiceTaxReasonTaxed},
		{Name: "VAT", Jurisdiction: "Germany", Country: "DE", Rate: "0", TaxableAmount: "447.00", Amount: "0.00", Reason: billingv1alpha1.InvoiceTaxReasonReverseCharge},
		{Name: "Sales Tax", Jurisdiction: "Texas", Country: "US", State: "TX", Rate: "0", TaxableAmount: "447.00", Amount: "0.00", Reason: billingv1alpha1.InvoiceTaxReasonNotCollecting},
		{Name: "Retail Delivery Fee", Jurisdiction: "Colorado", Country: "US", State: "CO", Amount: "0.28"},
		{Name: strings.Repeat("n", 128), Amount: "1.00", Reason: billingv1alpha1.InvoiceTaxReasonUnknown},
	}
	if !slices.Equal(got, want) {
		t.Errorf("invoiceTaxes() =\n%+v\nwant\n%+v", got, want)
	}
}

// Every value of the Stripe client's InvoiceTotalTaxTaxabilityReason
// (github.com/stripe/stripe-go/v87 v87.1.0, the version stripe-provider
// reads invoices with) has a deliberate place in the table. Stripe "may
// extend" the values: one that isn't listed is Unknown until it's added.
func TestInvoiceTaxReason_EveryStripeValue(t *testing.T) {
	stripeValues := map[string]billingv1alpha1.InvoiceTaxReason{
		"customer_exempt":        billingv1alpha1.InvoiceTaxReasonCustomerExempt,
		"not_available":          billingv1alpha1.InvoiceTaxReasonUnknown,
		"not_collecting":         billingv1alpha1.InvoiceTaxReasonNotCollecting,
		"not_subject_to_tax":     billingv1alpha1.InvoiceTaxReasonNotSubjectToTax,
		"not_supported":          billingv1alpha1.InvoiceTaxReasonUnknown,
		"portion_product_exempt": billingv1alpha1.InvoiceTaxReasonReducedRate,
		"portion_reduced_rated":  billingv1alpha1.InvoiceTaxReasonReducedRate,
		"portion_standard_rated": billingv1alpha1.InvoiceTaxReasonReducedRate,
		"product_exempt":         billingv1alpha1.InvoiceTaxReasonProductExempt,
		"product_exempt_holiday": billingv1alpha1.InvoiceTaxReasonProductExempt,
		"proportionally_rated":   billingv1alpha1.InvoiceTaxReasonTaxed,
		"reduced_rated":          billingv1alpha1.InvoiceTaxReasonReducedRate,
		"reverse_charge":         billingv1alpha1.InvoiceTaxReasonReverseCharge,
		"standard_rated":         billingv1alpha1.InvoiceTaxReasonTaxed,
		"taxable_basis_reduced":  billingv1alpha1.InvoiceTaxReasonReducedRate,
		"zero_rated":             billingv1alpha1.InvoiceTaxReasonZeroRated,
	}
	for value, want := range stripeValues {
		if _, listed := invoiceTaxReasons[value]; !listed {
			t.Errorf("Stripe's %q isn't in invoiceTaxReasons", value)
		}
		if got := invoiceTaxReason(value); got != want {
			t.Errorf("invoiceTaxReason(%q) = %q, want %q", value, got, want)
		}
	}
	for value := range invoiceTaxReasons {
		if _, ok := stripeValues[value]; !ok {
			t.Errorf("invoiceTaxReasons has %q, which isn't one of Stripe's values", value)
		}
	}
	// Every reason billing has that Stripe can give is reachable.
	reached := map[billingv1alpha1.InvoiceTaxReason]bool{}
	for _, reason := range invoiceTaxReasons {
		reached[reason] = true
	}
	for _, reason := range []billingv1alpha1.InvoiceTaxReason{
		billingv1alpha1.InvoiceTaxReasonTaxed, billingv1alpha1.InvoiceTaxReasonReducedRate, billingv1alpha1.InvoiceTaxReasonZeroRated,
		billingv1alpha1.InvoiceTaxReasonReverseCharge, billingv1alpha1.InvoiceTaxReasonCustomerExempt, billingv1alpha1.InvoiceTaxReasonProductExempt,
		billingv1alpha1.InvoiceTaxReasonNotCollecting, billingv1alpha1.InvoiceTaxReasonNotSubjectToTax, billingv1alpha1.InvoiceTaxReasonUnknown,
	} {
		if !reached[reason] {
			t.Errorf("no Stripe value maps to %s", reason)
		}
	}
	if got := invoiceTaxReason("a_reason_stripe_adds_later"); got != billingv1alpha1.InvoiceTaxReasonUnknown {
		t.Errorf("an unlisted value = %q, want Unknown", got)
	}
	if got := invoiceTaxReason(""); got != "" {
		t.Errorf("no reason = %q, want unset", got)
	}
}

func TestOpenMeterLineIsUsage(t *testing.T) {
	tests := []struct {
		name string
		line om.InvoiceLine
		want bool
	}{
		{"a flat price is a fee", om.InvoiceLine{RateCard: &om.InvoiceUsageBasedRateCard{Price: flatPrice(t)}}, false},
		{"a unit price is usage", om.InvoiceLine{RateCard: &om.InvoiceUsageBasedRateCard{Price: unitPrice(t), FeatureKey: strp("cpu")}}, true},
		{"the line's own price, without a rate card", om.InvoiceLine{Price: unitPrice(t)}, true},
		{"the price decides, not the feature", om.InvoiceLine{RateCard: &om.InvoiceUsageBasedRateCard{Price: flatPrice(t), FeatureKey: strp("seats")}}, false},
		{"no price, a feature: usage", om.InvoiceLine{FeatureKey: strp("cpu")}, true},
		{"no price, no feature: a fee", om.InvoiceLine{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := openMeterLineIsUsage(tt.line); got != tt.want {
				t.Errorf("openMeterLineIsUsage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriterLineSource(t *testing.T) {
	line := func(pricing string, metadata map[string]string) stripev1alpha1.StripeInvoiceLine {
		return stripev1alpha1.StripeInvoiceLine{
			Key:               "k",
			ServicePricingRef: stripev1alpha1.ServicePricingRef{Namespace: "milo-system", Name: pricing},
			Metadata:          metadata,
		}
	}
	openMeter := map[string]om.InvoiceLine{"01FEE": {Id: "01FEE", RateCard: &om.InvoiceUsageBasedRateCard{Price: flatPrice(t)}}}

	// A line whose OpenMeter line isn't on the invoice has no source.
	if got := writerLineSource(line("rack-v1", map[string]string{lineMetadataOpenMeterLine: "01GONE"}), openMeter, "custom-charge", "org-a"); got != nil {
		t.Errorf("source = %+v, want none", got)
	}
	// A charge in another namespace is still a Charge, with no ref: a
	// chargeRef names a Charge in the invoice's namespace.
	got := writerLineSource(line("install-v1", map[string]string{lineMetadataCharge: "org-b/install"}), openMeter, "custom-charge", "org-a")
	if got == nil || got.Type != billingv1alpha1.InvoiceLineSourceCharge || got.ChargeRef != nil || got.ServicePricingRef == nil {
		t.Errorf("source = %+v", got)
	}
	// The custom charge pricing only stands in for a charge without one.
	got = writerLineSource(line("custom-charge", map[string]string{lineMetadataOpenMeterLine: "01FEE"}), openMeter, "custom-charge", "org-a")
	if got == nil || got.Type != billingv1alpha1.InvoiceLineSourceFee || got.ServicePricingRef == nil {
		t.Errorf("source = %+v, want a Fee with its pricing", got)
	}
}

// Lines are all or nothing: without Stripe's amounts for one, the lines
// already projected stay.
func TestWriterInvoiceLines_WaitsForStripesAmounts(t *testing.T) {
	si := detailStripeInvoice()
	si.Status.Lines = si.Status.Lines[:3]
	if lines, ok := writerInvoiceLines(si, detailOpenMeterInvoice(t, om.InvoiceStatusIssued), "custom-charge", "org-a"); ok {
		t.Errorf("lines = %+v, want none while a line has no amounts", lines)
	}

	// An invoice finalized before stripe-provider recorded tax codes still
	// knows a line's own override.
	si = detailStripeInvoice()
	for i := range si.Status.Lines {
		si.Status.Lines[i].TaxCode = ""
	}
	lines, ok := writerInvoiceLines(si, detailOpenMeterInvoice(t, om.InvoiceStatusIssued), "custom-charge", "org-a")
	if !ok || lines[0].TaxCode != "txcd_10000000" || lines[1].TaxCode != "" {
		t.Errorf("tax codes = %q, %q; want the fee's own override and nothing for the tier", lines[0].TaxCode, lines[1].TaxCode)
	}
}

func TestInvoicePayments(t *testing.T) {
	at := metav1.NewTime(detailIssuedAt)
	got := invoicePayments([]stripev1alpha1.StripeInvoicePayment{
		{ID: "inpay_card", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "10.00", Time: at,
			Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodCard, Brand: "visa", Last4: "4242", StripePaymentMethodID: "pm_card"}},
		{ID: "inpay_bank", Status: stripev1alpha1.StripeInvoicePaymentStatusPending, Amount: "20.00", Time: at,
			Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodBankAccount, BankName: "STRIPE TEST BANK", Last4: "6789", StripePaymentMethodID: "pm_gone"}},
		{ID: "inpay_wire", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "30.00", Time: at,
			Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodOutOfBand}},
		{ID: "inpay_new", Status: stripev1alpha1.StripeInvoicePaymentStatusCanceled, Amount: "40.00", Time: at,
			Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: "Crypto"}},
		// A failure reason on a payment that didn't fail isn't one.
		{ID: "inpay_stale", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "50.00", Time: at, FailureReason: "Declined"},
		// What billing's schema would refuse is left out.
		{ID: "inpay_bad", Status: "Disputed", Amount: "60.00", Time: at},
		{ID: "inpay_negative", Status: stripev1alpha1.StripeInvoicePaymentStatusSucceeded, Amount: "-5.00", Time: at},
	}, map[string]string{"pm_card": "card-main"})

	if len(got) != 5 {
		t.Fatalf("payments = %+v, want five", got)
	}
	if m := got[0].Method; m.Type != billingv1alpha1.InvoicePaymentMethodCard || m.PaymentMethodRef == nil || m.PaymentMethodRef.Name != "card-main" {
		t.Errorf("card = %+v", m)
	}
	// A payment method the account no longer has: how it was paid, and no
	// reference.
	if m := got[1].Method; m.Type != billingv1alpha1.InvoicePaymentMethodBankAccount || m.BankName != "STRIPE TEST BANK" || m.Last4 != "6789" || m.PaymentMethodRef != nil {
		t.Errorf("bank account = %+v", m)
	}
	if m := got[2].Method; m.Type != billingv1alpha1.InvoicePaymentMethodOutOfBand || m.PaymentMethodRef != nil {
		t.Errorf("out of band = %+v", m)
	}
	if got[3].Status != billingv1alpha1.InvoicePaymentStatusCanceled || got[3].Method.Type != billingv1alpha1.InvoicePaymentMethodOther {
		t.Errorf("canceled = %+v (%+v)", got[3], got[3].Method)
	}
	if got[4].FailureReason != "" || got[4].Method != nil {
		t.Errorf("succeeded payment = %+v, want no failure reason and no method", got[4])
	}
}

// The account's PaymentMethods are read once for all of its invoices, and
// not at all when no payment names one.
func TestWriterDetail_PaymentMethodsAreReadOnce(t *testing.T) {
	loads := 0
	d := &writerDetail{loadPaymentMethods: func(context.Context) (map[string]string, error) {
		loads++
		return map[string]string{"pm_card": "card-main"}, nil
	}}
	transfer := []stripev1alpha1.StripeInvoicePayment{{ID: "inpay_1", Method: &stripev1alpha1.StripeInvoicePaymentMethod{Type: stripev1alpha1.StripeInvoicePaymentMethodBankTransfer}}}
	if _, err := d.paymentMethodNames(context.Background(), transfer); err != nil || loads != 0 {
		t.Errorf("read the payment methods %d times for a bank transfer (err %v), want none", loads, err)
	}
	card := []stripev1alpha1.StripeInvoicePayment{cardPayment(stripev1alpha1.StripeInvoicePaymentStatusSucceeded, detailIssuedAt)}
	for range 3 {
		names, err := d.paymentMethodNames(context.Background(), card)
		if err != nil || names["pm_card"] != "card-main" {
			t.Fatalf("names = %v, err %v", names, err)
		}
	}
	if loads != 1 {
		t.Errorf("read the payment methods %d times for three invoices, want once", loads)
	}
}

// An invoice OpenMeter's Stripe app wrote has no StripeInvoice: it gets the
// dates and amounts already read, and no lines, taxes or payments. Its
// failed attempts are still read from Stripe.
func TestInvoiceDetail_InvoiceWithoutAStripeInvoice(t *testing.T) {
	issuedAt := time.Date(2026, 11, 3, 12, 0, 5, 0, time.UTC)
	inv := inStripe(omInvoice("01OLD", om.InvoiceStatusIssued, "447.00"), "in_old")
	inv.IssuedAt = &issuedAt
	inv.Totals = om.InvoiceTotals{Amount: "450", ChargesTotal: "30", DiscountsTotal: "33", TaxesTotal: "0", Total: "447.00"}
	failed := failedStripeInvoice("in_old")
	failed.Total, failed.AmountDue, failed.AmountRemaining, failed.StartingBalance = 44700, 44700, 44700, -1250
	failed.Metadata = map[string]string{stripe.MetadataOpenMeterInvoiceID: "01OLD"}

	// The writer is on, and wrote another invoice: this one isn't its.
	r, k8s, account, fake := newStripeInvoiceSyncReconciler(t, []om.Invoice{inv}, []stripe.Invoice{failed}, detailStripeInvoice())
	r.InvoiceWriter = &InvoiceWriter{CustomChargePricing: "custom-charge", appID: writerApp}
	rec := &timelineRecorder{}
	r.Recorder = rec
	fake.attempts = map[string]*stripe.PaymentAttempt{"in_old": {Status: stripe.PaymentIntentRequiresPaymentMethod, DeclineCode: "insufficient_funds"}}
	syncInvoices(t, r, account, 3)

	s := listMiloInvoices(t, k8s)["01OLD"].Status
	if s.IssuedAt == nil || !s.IssuedAt.Time.Equal(issuedAt) || s.VoidedAt != nil || s.VoidReason != "" {
		t.Errorf("issuedAt %v, voidedAt %v %q; want OpenMeter's issue time", s.IssuedAt, s.VoidedAt, s.VoidReason)
	}
	// OpenMeter's own: its amount and charges, its discounts, and no tax
	// (it works none out). The balance Stripe carried is Stripe's.
	if s.Subtotal != "480" || s.Discount != "33" || s.Tax != "" || s.Total != "447.00" || s.StartingBalance != "-12.50" {
		t.Errorf("subtotal/discount/tax/total/startingBalance = %s/%s/%q/%s/%s", s.Subtotal, s.Discount, s.Tax, s.Total, s.StartingBalance)
	}
	if len(s.Lines) != 0 || len(s.Taxes) != 0 || len(s.Payments) != 0 || len(s.CreditNotes)+len(s.Refunds)+len(s.Disputes) != 0 {
		t.Errorf("lines %d, taxes %d, payments %d, credit notes %d, refunds %d, disputes %d; want none",
			len(s.Lines), len(s.Taxes), len(s.Payments), len(s.CreditNotes), len(s.Refunds), len(s.Disputes))
	}
	want := []string{billingv1alpha1.EventReasonInvoiceIssued, billingv1alpha1.EventReasonInvoicePaymentFailed}
	if got := rec.reasons(); !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if fake.attemptCalls != 1 {
		t.Errorf("read the payment attempt from Stripe %d times, want once", fake.attemptCalls)
	}

	// Voided in OpenMeter and in Stripe.
	voidedAt := issuedAt.AddDate(0, 0, 4)
	voided := inStripe(omInvoice("01OLD", om.InvoiceStatusVoided, "447.00"), "in_old")
	voided.IssuedAt, voided.VoidedAt = &issuedAt, &voidedAt
	r.OpenMeterClient = &invoiceListOpenMeterClient{invoices: []om.Invoice{voided}}
	inStripeVoid := stripeInvoice("in_old", stripe.InvoiceStatusVoid, 44700)
	inStripeVoid.Metadata = failed.Metadata
	fake.customers[testStripeCustomer] = []stripe.Invoice{inStripeVoid}
	syncInvoices(t, r, account, 2)
	s = listMiloInvoices(t, k8s)["01OLD"].Status
	if s.VoidReason != billingv1alpha1.InvoiceVoidReasonVoided || s.VoidedAt == nil || !s.VoidedAt.Time.Equal(voidedAt) {
		t.Errorf("voidReason %q, voidedAt %v", s.VoidReason, s.VoidedAt)
	}
	if got := rec.reasons(); !slices.Equal(got, append(want, billingv1alpha1.EventReasonInvoiceVoided)) {
		t.Errorf("events = %v", got)
	}
}

// An invoice created in Stripe gets what the list of the customer's Stripe
// invoices already says.
func TestProjectStripeInvoiceDetail(t *testing.T) {
	finalized, uncollectible := time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	excludingTax := int64(165000)
	inv := stripeInvoice("in_manual", stripe.InvoiceStatusUncollectible, 180000)
	inv.FinalizedAt, inv.MarkedUncollectibleAt = &finalized, &uncollectible
	inv.TotalExcludingTax, inv.Discount, inv.StartingBalance = &excludingTax, 15000, 2500

	obj := &billingv1alpha1.Invoice{}
	projectStripeInvoiceStatus(obj, baseBillingAccount(), &inv, uncollectible.AddDate(0, 0, 1))
	s := obj.Status
	if s.IssuedAt == nil || !s.IssuedAt.Time.Equal(finalized) || s.VoidReason != billingv1alpha1.InvoiceVoidReasonUncollectible ||
		s.VoidedAt == nil || !s.VoidedAt.Time.Equal(uncollectible) {
		t.Errorf("issuedAt %v, voidedAt %v, voidReason %q", s.IssuedAt, s.VoidedAt, s.VoidReason)
	}
	// 1800.00 = 1800.00 before discounts - 150.00 + 150.00 tax.
	if s.Subtotal != "1800.00" || s.Discount != "150.00" || s.Tax != "150.00" || s.Total != "1800.00" || s.StartingBalance != "25.00" {
		t.Errorf("subtotal/discount/tax/total/startingBalance = %s/%s/%s/%s/%s", s.Subtotal, s.Discount, s.Tax, s.Total, s.StartingBalance)
	}
	if len(s.Lines)+len(s.Taxes)+len(s.Payments) != 0 {
		t.Errorf("lines, taxes or payments on an invoice created in Stripe: %+v", s)
	}

	// An open invoice Stripe gives no total before tax for.
	open := stripeInvoice("in_open", stripe.InvoiceStatusOpen, 5000)
	obj = &billingv1alpha1.Invoice{}
	projectStripeInvoiceStatus(obj, baseBillingAccount(), &open, finalized)
	if s := obj.Status; s.IssuedAt != nil || s.VoidedAt != nil || s.VoidReason != "" || s.Subtotal != "" || s.Tax != "" || s.StartingBalance != "" {
		t.Errorf("status = %+v, want nothing that isn't known", s)
	}
}

// Turning the writer off doesn't take the detail off the invoices it wrote.
func TestInvoiceDetail_KeptWithTheWriterOff(t *testing.T) {
	h := newDetailHarness(t)
	h.step(om.InvoiceStatusIssued, detailStripe(stripe.InvoiceStatusOpen), nil)
	h.r.InvoiceWriter, h.r.stripeInvoicesServed = nil, true
	syncInvoices(t, h.r, h.account, 2)
	if s := h.invoice().Status; len(s.Lines) != 4 || s.Tax != "36.88" || s.Total != "483.88" {
		t.Errorf("lines %d, tax %s, total %s; want the detail kept", len(s.Lines), s.Tax, s.Total)
	}
}
