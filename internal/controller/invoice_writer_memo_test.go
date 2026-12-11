// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

func memoAccount(contract *billingv1alpha1.BillingAccountContract) *billingv1alpha1.BillingAccount {
	return &billingv1alpha1.BillingAccount{Status: billingv1alpha1.BillingAccountStatus{Contract: contract}}
}

func memoContract(startsAt time.Time, memo string) *billingv1alpha1.BillingAccountContract {
	return &billingv1alpha1.BillingAccountContract{StartsAt: metav1.NewTime(startsAt), InvoiceMemo: memo}
}

func stopped(c *billingv1alpha1.BillingAccountContract, at time.Time) *billingv1alpha1.BillingAccountContract {
	c.Term = &billingv1alpha1.BillingAccountContractTerm{Phase: billingv1alpha1.ContractTermPhaseStopped, EndsAt: metav1.NewTime(at)}
	return c
}

func periodInvoice(from, to time.Time) om.Invoice {
	return om.Invoice{Id: "01INVOICE", Period: &om.Period{From: from, To: to}}
}

func TestInvoiceMemo(t *testing.T) {
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	feb := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	jan15 := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	month := periodInvoice(jan, feb)

	for _, tt := range []struct {
		name    string
		account *billingv1alpha1.BillingAccount
		inv     om.Invoice
		want    string
	}{
		{name: "no contract", account: memoAccount(nil), inv: month},
		{name: "a contract without a memo", account: memoAccount(memoContract(jan, "")), inv: month},
		{name: "a contract in force", inv: month,
			account: memoAccount(memoContract(jan, " Year 1 of 3\nPer order form 2026-118 ")),
			want:    "Year 1 of 3\nPer order form 2026-118"},
		{name: "a contract starting partway through the period", inv: month,
			account: memoAccount(memoContract(jan15, "Year 1 of 3")), want: "Year 1 of 3"},
		{name: "a contract starting when the period ends", inv: month,
			account: memoAccount(memoContract(feb, "Year 1 of 3"))},
		{name: "a contract stopped partway through the period", inv: month,
			account: memoAccount(stopped(memoContract(jan.AddDate(-1, 0, 0), "Year 1 of 1"), jan15)), want: "Year 1 of 1"},
		{name: "a contract stopped before the period", inv: periodInvoice(feb, feb.AddDate(0, 1, 0)),
			account: memoAccount(stopped(memoContract(jan.AddDate(-1, 0, 0), "Year 1 of 1"), jan15))},
		{name: "a charge invoiced on its own, on the contract's first day", inv: periodInvoice(jan15, jan15),
			account: memoAccount(memoContract(jan15, "Year 1 of 3")), want: "Year 1 of 3"},
		{name: "a charge invoiced on its own, before the contract", inv: periodInvoice(jan, jan),
			account: memoAccount(memoContract(jan15, "Year 1 of 3"))},
		{name: "an invoice with no period, contract in force",
			account: memoAccount(memoContract(jan, "Year 1 of 3")), want: "Year 1 of 3"},
		{name: "an invoice with no period, contract stopped",
			account: memoAccount(stopped(memoContract(jan, "Year 1 of 1"), jan15))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := invoiceMemo(tt.account, tt.inv); got != tt.want {
				t.Errorf("invoiceMemo() = %q, want %q", got, tt.want)
			}
		})
	}
}

// setContractMemo gives the harness's account a contract, started before
// the invoice's period, with memo ("" for none).
func (h *writerHarness) setContractMemo(t *testing.T, memo string) {
	t.Helper()
	var account billingv1alpha1.BillingAccount
	if err := h.k8s.Get(context.Background(), client.ObjectKeyFromObject(h.acc), &account); err != nil {
		t.Fatal(err)
	}
	account.Status.Contract = memoContract(writerPeriod.From.AddDate(0, -3, 0), memo)
	if err := h.k8s.Status().Update(context.Background(), &account); err != nil {
		t.Fatal(err)
	}
}

func TestInvoiceWriter_PrintsTheContractMemo(t *testing.T) {
	h := newWriterHarness(t)
	h.setContractMemo(t, "Year 1 of 3")
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)}
	h.run(t)
	if got := h.stripeInvoice(t).Spec.Memo; got != "Year 1 of 3" {
		t.Fatalf("memo = %q, want the contract's", got)
	}

	// Staff change the contract's memo before the invoice is issued.
	h.setContractMemo(t, "Year 2 of 3")
	h.run(t)
	if got := h.stripeInvoice(t).Spec.Memo; got != "Year 2 of 3" {
		t.Fatalf("memo = %q, want the new contract memo", got)
	}

	// Written and issued: finalized with it.
	h.stripeProviderSyncs(t, "430.00", "33.00")
	h.run(t)
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusIssuingSyncing)}
	h.run(t)
	si := h.stripeInvoice(t)
	if !si.Spec.Finalize {
		t.Fatalf("StripeInvoice not marked to finalize: %+v", si.Status.Conditions)
	}
	_ = drainEvents(h.rec)

	// Changed once it's marked to finalize: the invoice keeps the memo it
	// was written with, and isn't held.
	h.setContractMemo(t, "Year 3 of 3")
	h.run(t)
	if got := h.stripeInvoice(t).Spec.Memo; got != "Year 2 of 3" {
		t.Errorf("memo = %q after finalize, want it left as written", got)
	}
	if ev := drainEvents(h.rec); strings.Contains(ev, "memo") {
		t.Errorf("events = %q, want the invoice not held over its memo", ev)
	}
}

func TestInvoiceWriter_ClearsARemovedContractMemo(t *testing.T) {
	h := newWriterHarness(t)
	h.setContractMemo(t, "Year 1 of 3")
	h.omc.invoices = []om.Invoice{writerInvoice(openmeter.InvoiceExtendedStatusDraftSyncing)}
	h.run(t)
	if got := h.stripeInvoice(t).Spec.Memo; got != "Year 1 of 3" {
		t.Fatalf("memo = %q, want the contract's", got)
	}

	h.setContractMemo(t, "")
	h.run(t)
	if got := h.stripeInvoice(t).Spec.Memo; got != "" {
		t.Errorf("memo = %q, want it cleared", got)
	}
}
