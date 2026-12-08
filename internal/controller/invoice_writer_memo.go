// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"strings"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// invoiceMemo is the StripeInvoice's spec.memo: the account's contract
// memo when the invoice is in the contract's force, "" otherwise. Billing
// keeps it within the 500 characters Stripe takes.
func invoiceMemo(account *billingv1alpha1.BillingAccount, inv om.Invoice) string {
	if !contractMemoApplies(account.Status.Contract, inv) {
		return ""
	}
	return strings.TrimSpace(account.Status.Contract.InvoiceMemo)
}

// contractMemoApplies reports whether the account's contract memo goes on
// inv: the contract has one, and inv's billing period overlaps the
// contract, from its start to when it stopped. An invoice for a moment,
// such as one for a charge invoiced on its own, is in force from the
// contract's start. An invoice with no period at all gets it unless the
// contract has stopped.
func contractMemoApplies(contract *billingv1alpha1.BillingAccountContract, inv om.Invoice) bool {
	if contract == nil || contract.InvoiceMemo == "" {
		return false
	}
	var stoppedAt time.Time
	if term := contract.Term; term != nil && term.Phase == billingv1alpha1.ContractTermPhaseStopped {
		stoppedAt = term.EndsAt.Time
	}
	from, to, ok := invoiceBillingPeriod(inv)
	if !ok {
		return stoppedAt.IsZero()
	}
	start := contract.StartsAt.Time
	startsInForce := to.After(start) || (!to.After(from) && !from.Before(start))
	return startsInForce && (stoppedAt.IsZero() || from.Before(stoppedAt))
}
