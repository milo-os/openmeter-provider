// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	om "github.com/openmeterio/openmeter/api/client/go"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// setCharge changes the harness's remote-hands Charge.
func (h *writerHarness) setCharge(t *testing.T, change func(*billingv1alpha1.Charge)) {
	t.Helper()
	var c billingv1alpha1.Charge
	if err := h.k8s.Get(context.Background(), types.NamespacedName{Namespace: "org-a", Name: "remote-hands"}, &c); err != nil {
		t.Fatal(err)
	}
	change(&c)
	if err := h.k8s.Update(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
}

// addCharge adds a second staff charge, due its own days later, to the
// invoice and the cluster.
func (h *writerHarness) addCharge(t *testing.T, inv *om.Invoice, days *int32) {
	t.Helper()
	c := &billingv1alpha1.Charge{
		ObjectMeta: metav1.ObjectMeta{Name: "cabling", Namespace: "org-a", UID: "cabling-uid"},
		Spec: billingv1alpha1.ChargeSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: "acme"},
			Description:       "Cabling", Quantity: "1", UnitAmount: "20.00", DaysUntilDue: days,
		},
	}
	if err := h.k8s.Create(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	*inv.Lines = append(*inv.Lines, om.InvoiceLine{
		Id: "01LINECABLING", Name: "Cabling", Status: om.InvoiceLineStatusValid, Period: writerPeriod,
		Metadata: &om.Metadata{openmeter.ChargeMetadataKey: "org-a/cabling", openmeter.ChargeUIDMetadataKey: "cabling-uid"},
		Totals:   om.InvoiceTotals{Amount: "20"},
	})
	inv.Totals.Amount = "450"
}

// chargesOnly is writerInvoice with only its staff charge, as an invoice
// for charges invoiced now is: no usage or fees.
func chargesOnly(inv om.Invoice) om.Invoice {
	var lines []om.InvoiceLine
	for _, l := range *inv.Lines {
		if lineMetadata(l.Metadata)[openmeter.ChargeMetadataKey] != "" {
			lines = append(lines, l)
		}
	}
	inv.Lines = &lines
	inv.Totals = om.InvoiceTotals{Amount: "100", DiscountsTotal: "0"}
	return inv
}

func TestInvoiceWriter_LeavesTheDueDaysToTheAccountWhenNoChargeSetsThem(t *testing.T) {
	h := newWriterHarness(t)
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)}
	h.run(t)
	si := h.stripeInvoice(t)
	if si.Spec.DaysUntilDue != nil {
		t.Errorf("daysUntilDue = %d, want unset", *si.Spec.DaysUntilDue)
	}
	if _, ok := si.Spec.Lines[2].Metadata[lineMetadataPricingUnit]; ok {
		t.Errorf("charge line metadata = %v, want no pricing unit", si.Spec.Lines[2].Metadata)
	}
}

func TestInvoiceWriter_GivesTheInvoiceItsChargesDueDays(t *testing.T) {
	h := newWriterHarness(t)
	h.setCharge(t, func(c *billingv1alpha1.Charge) {
		c.Spec.DaysUntilDue = ptr.To(int32(14))
		c.Spec.PricingUnit = "hr"
	})
	h.omc.invoices = []om.Invoice{chargesOnly(writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing))}
	h.run(t)

	si := h.stripeInvoice(t)
	if si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 14 {
		t.Fatalf("daysUntilDue = %v, want 14", si.Spec.DaysUntilDue)
	}
	if got := si.Spec.Lines[0].Metadata[lineMetadataPricingUnit]; got != "hr" {
		t.Errorf("charge line pricing_unit = %q, want hr", got)
	}

	// Nothing changed: the StripeInvoice isn't written again.
	version := si.ResourceVersion
	h.run(t)
	if si = h.stripeInvoice(t); si.ResourceVersion != version {
		t.Errorf("StripeInvoice rewritten on an unchanged pass: %+v", si.Spec)
	}

	// Staff change the charge's due days before it's issued: only the
	// days change.
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(7)) })
	h.run(t)
	if si = h.stripeInvoice(t); si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 7 {
		t.Fatalf("daysUntilDue = %v, want 7", si.Spec.DaysUntilDue)
	}

	// Written and issued: finalized with them.
	h.stripeProviderSyncs(t, "100.00", "0.00")
	h.run(t)
	h.omc.invoices = []om.Invoice{chargesOnly(writerInvoice(openmeter.InvoiceExtendedStatusIssuingSyncing))}
	h.run(t)
	si = h.stripeInvoice(t)
	if !si.Spec.Finalize || si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 7 {
		t.Fatalf("finalize = %v, daysUntilDue = %v; want finalized due in 7 days", si.Spec.Finalize, si.Spec.DaysUntilDue)
	}

	// Changed once it's marked to finalize: held, not rewritten.
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(30)) })
	h.run(t)
	if si = h.stripeInvoice(t); *si.Spec.DaysUntilDue != 7 {
		t.Errorf("daysUntilDue = %d after finalize, want 7", *si.Spec.DaysUntilDue)
	}
	if ev := drainEvents(h.rec); !strings.Contains(ev, "due days changed") {
		t.Errorf("events = %q, want the invoice held", ev)
	}
}

func TestInvoiceWriter_HoldsAnInvoiceWhoseChargesDisagreeOnTheDueDate(t *testing.T) {
	h := newWriterHarness(t)
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(30)) })
	inv := chargesOnly(writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing))
	h.addCharge(t, &inv, ptr.To(int32(14)))
	inv.Totals.Amount = "120"
	h.omc.invoices = []om.Invoice{inv}
	h.run(t)

	var si stripev1alpha1.StripeInvoice
	err := h.k8s.Get(context.Background(), types.NamespacedName{Namespace: "org-a", Name: "openmeter-01invoice"}, &si)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("StripeInvoice written (err %v, spec %+v); want the invoice held", err, si.Spec)
	}
	ev := drainEvents(h.rec)
	for _, want := range []string{"charge org-a/remote-hands is due in 30 days", "charge org-a/cabling is due in 14 days", "correct the charges"} {
		if !strings.Contains(ev, want) {
			t.Errorf("events = %q, want %q", ev, want)
		}
	}
	if len(h.omc.issued) > 0 {
		t.Errorf("issued = %v, want nothing issued", h.omc.issued)
	}
}

func TestInvoiceWriter_DoesntFinalizeAnInvoiceOnceItsChargesDisagree(t *testing.T) {
	h := newWriterHarness(t)
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(14)) })
	inv := chargesOnly(writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing))
	h.addCharge(t, &inv, ptr.To(int32(14)))
	inv.Totals.Amount = "120"
	h.omc.invoices = []om.Invoice{inv}
	h.run(t)
	if si := h.stripeInvoice(t); si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 14 {
		t.Fatalf("daysUntilDue = %v, want 14 from both charges", si.Spec.DaysUntilDue)
	}
	h.stripeProviderSyncs(t, "120.00", "0.00")
	h.run(t)
	_ = drainEvents(h.rec)

	// One charge now says 30 days: the invoice is held, not finalized at
	// either.
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(30)) })
	issuing := inv
	issuing.Status = om.InvoiceStatus(strings.Split(openmeter.InvoiceExtendedStatusIssuingSyncing, ".")[0])
	issuing.StatusDetails = om.InvoiceStatusDetails{ExtendedStatus: openmeter.InvoiceExtendedStatusIssuingSyncing}
	h.omc.invoices = []om.Invoice{issuing}
	h.run(t)

	si := h.stripeInvoice(t)
	if si.Spec.Finalize {
		t.Error("StripeInvoice marked to finalize; want it held")
	}
	if *si.Spec.DaysUntilDue != 14 {
		t.Errorf("daysUntilDue = %d, want 14 left as written", *si.Spec.DaysUntilDue)
	}
	if ev := drainEvents(h.rec); !strings.Contains(ev, "charge org-a/remote-hands is due in 30 days") ||
		!strings.Contains(ev, "charge org-a/cabling is due in 14 days") {
		t.Errorf("events = %q, want the invoice held, naming each charge's due date", ev)
	}
}

func TestInvoiceWriter_HoldsAnInvoiceWhoseChargeIsDueBeforeItsOtherLines(t *testing.T) {
	h := newWriterHarness(t)
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(14)) })
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)}
	h.run(t)

	var si stripev1alpha1.StripeInvoice
	if err := h.k8s.Get(context.Background(), types.NamespacedName{Namespace: "org-a", Name: "openmeter-01invoice"}, &si); !apierrors.IsNotFound(err) {
		t.Fatalf("StripeInvoice written (err %v); want the invoice held", err)
	}
	if ev := drainEvents(h.rec); !strings.Contains(ev, "line 01LINERACK (Rack) is due by the account's payment terms") {
		t.Errorf("events = %q, want the rack line named", ev)
	}
}

func TestInvoiceDaysUntilDue(t *testing.T) {
	terms := lineDueDays{line: "line 01USAGE (Usage)"}
	due := func(name string, days int32) lineDueDays { return lineDueDays{line: "charge " + name, days: ptr.To(days)} }
	for _, tt := range []struct {
		name string
		dues []lineDueDays
		want *int32
		held bool
	}{
		{"none", nil, nil, false},
		{"by the payment terms", []lineDueDays{terms}, nil, false},
		{"one", []lineDueDays{due("a", 14)}, ptr.To(int32(14)), false},
		{"agreeing", []lineDueDays{due("a", 14), due("b", 14)}, ptr.To(int32(14)), false},
		{"disagreeing", []lineDueDays{due("a", 30), due("b", 7)}, nil, true},
		{"a charge and the payment terms", []lineDueDays{due("a", 14), terms}, nil, true},
		{"the payment terms and a charge", []lineDueDays{terms, due("a", 14)}, nil, true},
	} {
		got, held := invoiceDaysUntilDue(tt.dues)
		if !ptr.Equal(got, tt.want) || (held != "") != tt.held {
			t.Errorf("%s: got %v, %q; want %v, held %v", tt.name, ptr.Deref(got, 0), held, ptr.Deref(tt.want, 0), tt.held)
		}
	}
}

func TestInvoiceWriter_RoundsASubCentUnitPriceToTheCent(t *testing.T) {
	for _, tt := range []struct {
		quantity, unit, want string
	}{
		// 192 × 26.480729 is 5084.299968.
		{"192", "26.480729", "5084.30"},
		{"1", "0.004999999999", "0.00"},
		// Half a cent rounds away from zero, as billing rounds. Billing
		// refuses an exact half cent, so this only pins the direction.
		{"1", "0.125", "0.13"},
		{"3", "0.005", "0.02"},
	} {
		h := newWriterHarness(t)
		h.setCharge(t, func(c *billingv1alpha1.Charge) {
			c.Spec.Quantity, c.Spec.UnitAmount = tt.quantity, tt.unit
		})
		inv := writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)
		l, _, held, err := h.r.chargeWriterLine(context.Background(), (*inv.Lines)[1], "org-a/remote-hands")
		if err != nil || held != "" {
			t.Fatalf("%s × %s: held %q, err %v", tt.quantity, tt.unit, held, err)
		}
		if l.Amount != tt.want || l.UnitAmount != tt.unit || l.Quantity != tt.quantity {
			t.Errorf("%s × %s: line = %s × %s = %s, want amount %s", tt.quantity, tt.unit, l.Quantity, l.UnitAmount, l.Amount, tt.want)
		}
	}
}

func TestDueDaysDropped(t *testing.T) {
	kept := &stripev1alpha1.StripeInvoice{Spec: stripev1alpha1.StripeInvoiceSpec{DaysUntilDue: ptr.To(int32(14))}}
	pruned := &stripev1alpha1.StripeInvoice{}
	if err := dueDaysDropped(kept, ptr.To(int32(14))); err != nil {
		t.Errorf("kept: %v", err)
	}
	if err := dueDaysDropped(pruned, nil); err != nil {
		t.Errorf("none wanted: %v", err)
	}
	var h heldError
	if err := dueDaysDropped(pruned, ptr.To(int32(14))); !errors.As(err, &h) || !strings.Contains(h.reason, "spec.daysUntilDue") {
		t.Errorf("pruned: %v, want the invoice held", err)
	}
}
