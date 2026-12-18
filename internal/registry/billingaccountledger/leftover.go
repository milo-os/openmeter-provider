// SPDX-License-Identifier: AGPL-3.0-only

package billingaccountledger

import (
	"regexp"
	"strings"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// amberfloInvoiceKeyAnnotation marks an Invoice made by amberflo-provider,
// the invoicing provider before this one.
const amberfloInvoiceKeyAnnotation = "amberflo.billing.miloapis.com/invoiceKey"

// Annotations this provider wrote on the Invoices it projected while
// OpenMeter invoiced accounts.
const (
	// invoiceKeyAnnotation is the id of the OpenMeter invoice an Invoice was
	// projected from.
	invoiceKeyAnnotation = "openmeter.miloapis.com/invoiceId"
	// stripeInvoiceKeyAnnotation is the id of the Stripe invoice an Invoice
	// is for: the one OpenMeter issued, or one staff created in Stripe.
	stripeInvoiceKeyAnnotation = "openmeter.miloapis.com/stripeInvoiceId"
)

// month is the end of the name this provider once gave an Invoice: the
// account's name and the month, with nothing after it.
var month = regexp.MustCompile(`^-[0-9]{4}-[0-9]{2}$`)

// leftover reports whether an Invoice is one nothing updates any more, so it
// isn't part of what the account owes:
//
//   - amberflo-provider's.
//   - This provider's for an invoice OpenMeter was still gathering, from
//     before it waited for OpenMeter to issue one. They're named
//     <account>-YYYY-MM; those it makes now end in a hash.
//
// Neither was ever sent, and both stay Open or PastDue for good. The cloud
// and staff portals leave out the same ones.
func leftover(inv *billingv1alpha1.Invoice) bool {
	if _, ok := inv.Annotations[amberfloInvoiceKeyAnnotation]; ok {
		return true
	}
	if _, ok := inv.Annotations[invoiceKeyAnnotation]; !ok {
		return false
	}
	rest, ok := strings.CutPrefix(inv.Name, inv.Spec.BillingAccountRef.Name)
	return ok && month.MatchString(rest)
}
