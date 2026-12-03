// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	om "github.com/openmeterio/openmeter/api/client/go"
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
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)}
	h.run(t)

	si := h.stripeInvoice(t)
	if si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 14 {
		t.Fatalf("daysUntilDue = %v, want 14", si.Spec.DaysUntilDue)
	}
	if got := si.Spec.Lines[2].Metadata[lineMetadataPricingUnit]; got != "hr" {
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
	h.stripeProviderSyncs(t, "430.00", "33.00")
	h.run(t)
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusIssuingSyncing)}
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

func TestInvoiceWriter_UsesTheSmallestDueDaysWhenChargesDisagree(t *testing.T) {
	h := newWriterHarness(t)
	h.setCharge(t, func(c *billingv1alpha1.Charge) { c.Spec.DaysUntilDue = ptr.To(int32(30)) })
	inv := writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)
	h.addCharge(t, &inv, ptr.To(int32(14)))
	h.omc.invoices = []om.Invoice{inv}
	h.run(t)

	si := h.stripeInvoice(t)
	if si.Spec.DaysUntilDue == nil || *si.Spec.DaysUntilDue != 14 {
		t.Fatalf("daysUntilDue = %v, want the smaller, 14", si.Spec.DaysUntilDue)
	}
	version := si.ResourceVersion
	h.run(t)
	if h.stripeInvoice(t).ResourceVersion != version {
		t.Error("StripeInvoice rewritten on an unchanged pass")
	}
}

func TestChargesDaysUntilDue(t *testing.T) {
	for _, tt := range []struct {
		name   string
		dues   []chargeDueDays
		want   *int32
		differ bool
	}{
		{"none", nil, nil, false},
		{"one", []chargeDueDays{{"a", 14}}, ptr.To(int32(14)), false},
		{"agreeing", []chargeDueDays{{"a", 14}, {"b", 14}}, ptr.To(int32(14)), false},
		{"disagreeing", []chargeDueDays{{"a", 30}, {"b", 7}, {"c", 14}}, ptr.To(int32(7)), true},
	} {
		got, differ := chargesDaysUntilDue(tt.dues)
		if !ptr.Equal(got, tt.want) || differ != tt.differ {
			t.Errorf("%s: got %v, %v; want %v, %v", tt.name, ptr.Deref(got, 0), differ, ptr.Deref(tt.want, 0), tt.differ)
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
