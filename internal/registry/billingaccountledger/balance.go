// SPDX-License-Identifier: AGPL-3.0-only

package billingaccountledger

import (
	"context"
	"fmt"
	"regexp"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/billing/api/usage/ledger"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/controller"
)

// customerBalance is what an account's StripeCustomer says about the
// balance Stripe holds for the customer. The zero value is a customer with
// nothing reported.
type customerBalance struct {
	// balance is the customer's balance now, as a signed decimal string:
	// positive for what they owe, negative for credit. Empty when
	// stripe-provider hasn't reported one.
	balance string
	// transactions are the changes Stripe made to the balance.
	transactions []stripev1alpha1.StripeCustomerBalanceTransaction
}

// Stripe's balance transaction types that an invoice or a credit note
// already accounts for, so they aren't ledger entries of their own:
//
//   - applied_to_invoice, unapplied_from_invoice: balance used on an
//     invoice, or handed back. The invoice's amountDue is already lower.
//   - invoice_too_small, invoice_too_large: an invoice Stripe couldn't
//     charge, carried in the balance to the next one.
//   - credit_note: a credit note credited to the balance, when the credit
//     note is on one of the account's invoices. An invoice OpenMeter made
//     doesn't list its credit notes, so there it's an Adjustment.
//
// Account credit stripe-provider moved for an invoice to use is left out too,
// whatever its type: the invoice's creditsApplied counts it.
//
// invoice_overpaid is an Overpayment. Every other type is an Adjustment:
// adjustment, initial and migration, which staff or an import made, and
// any type Stripe adds later, so that money it moves is never left out.
var (
	countedByInvoices = map[string]bool{
		"applied_to_invoice":     true,
		"unapplied_from_invoice": true,
		"invoice_too_small":      true,
		"invoice_too_large":      true,
		creditNoteType:           true,
	}
	overpaymentType = "invoice_overpaid"
)

const creditNoteType = "credit_note"

var signedAmount = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// balanceChanges are the customer's balance transactions as the ledger
// takes them. invoiceNames are the account's Invoice names by Stripe
// invoice id, which names the invoice an overpayment came from, and
// creditNotes the ids of the credit notes on its invoices. Amounts keep
// Stripe's sign, which is the ledger's.
func balanceChanges(transactions []stripev1alpha1.StripeCustomerBalanceTransaction, invoiceNames map[string]string, creditNotes map[string]bool) []ledger.BalanceChange {
	var out []ledger.BalanceChange
	for _, t := range transactions {
		// One read before stripe-provider reported creditNote can't be
		// looked for.
		unlisted := t.Type == creditNoteType && t.CreditNote != "" && !creditNotes[t.CreditNote]
		if t.AccountCredit || countedByInvoices[t.Type] && !unlisted || !signedAmount.MatchString(t.Amount) || t.Time.IsZero() {
			continue
		}
		change := ledger.BalanceChange{
			ID:     t.ID,
			Kind:   ledger.BalanceChangeAdjustment,
			Time:   t.Time.Time,
			Amount: t.Amount,
		}
		if t.Type == overpaymentType {
			change.Kind = ledger.BalanceChangeOverpayment
			change.InvoiceName = invoiceNames[t.Invoice]
		}
		out = append(out, change)
	}
	return out
}

// stripeInvoiceNames are the names of invoices by the id of the Stripe
// invoice each was projected from, which the controller keeps in an
// annotation. An invoice billing built has no annotation, so an overpayment
// of one names no invoice.
func stripeInvoiceNames(invoices []billingv1alpha1.Invoice) map[string]string {
	names := map[string]string{}
	for i := range invoices {
		if id := invoices[i].Annotations[controller.StripeInvoiceKeyAnnotation]; id != "" {
			names[id] = invoices[i].Name
		}
	}
	return names
}

// listedCreditNotes are the ids of the credit notes on invoices.
func listedCreditNotes(invoices []billingv1alpha1.Invoice) map[string]bool {
	ids := map[string]bool{}
	for i := range invoices {
		for _, cn := range invoices[i].Status.CreditNotes {
			ids[cn.ID] = true
		}
	}
	return ids
}

// ledgerAccount is what billing's ledger.Build works the account's ledger
// out from: its invoices, and the customer's balance with Stripe and the
// changes to it that no invoice counts.
func ledgerAccount(invoices []billingv1alpha1.Invoice, customer customerBalance) ledger.Account {
	return ledger.Account{
		Invoices:        invoices,
		CustomerBalance: customer.balance,
		BalanceChanges:  balanceChanges(customer.transactions, stripeInvoiceNames(invoices), listedCreditNotes(invoices)),
	}
}

// customer reads the balance of the account's Stripe customer from its
// StripeCustomer. An account without one, such as one that has never
// needed a Stripe customer, has no balance and no changes.
func (r *REST) customer(ctx context.Context, account *billingv1alpha1.BillingAccount) (customerBalance, error) {
	var sc stripev1alpha1.StripeCustomer
	if err := r.milo.Get(ctx, types.NamespacedName{Namespace: account.Namespace, Name: account.Name}, &sc); err != nil {
		if apierrors.IsNotFound(err) {
			return customerBalance{}, nil
		}
		return customerBalance{}, apierrors.NewInternalError(
			fmt.Errorf("reading the Stripe customer of %s/%s: %w", account.Namespace, account.Name, err))
	}
	return balanceOf(&sc, account), nil
}

// customersByName lists the namespace's StripeCustomers, once.
func (r *REST) customersByName(ctx context.Context, namespace string) (map[string]*stripev1alpha1.StripeCustomer, error) {
	var list stripev1alpha1.StripeCustomerList
	if err := r.milo.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("listing Stripe customers in %s: %w", namespace, err))
	}
	byName := make(map[string]*stripev1alpha1.StripeCustomer, len(list.Items))
	for i := range list.Items {
		byName[list.Items[i].Name] = &list.Items[i]
	}
	return byName, nil
}

// balanceOf is what the account's StripeCustomer says about its balance.
// stripe-provider names the StripeCustomer after the account and makes the
// account its controller: one controlled by another UID was left by an
// earlier account with the same name, and says nothing about this one. A
// balance that isn't a number is left out, as one not reported yet is: the
// ledger then says it wasn't checked against the customer's balance by
// having no customerBalance.
func balanceOf(sc *stripev1alpha1.StripeCustomer, account *billingv1alpha1.BillingAccount) customerBalance {
	if sc == nil {
		return customerBalance{}
	}
	if owner := metav1.GetControllerOf(sc); owner == nil || owner.UID != account.UID {
		return customerBalance{}
	}
	out := customerBalance{transactions: sc.Status.BalanceTransactions}
	if signedAmount.MatchString(sc.Status.Balance) {
		out.balance = sc.Status.Balance
	}
	return out
}
