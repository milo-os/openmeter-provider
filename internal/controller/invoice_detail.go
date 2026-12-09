// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	"github.com/shopspring/decimal"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/stripe"
)

// Invoice detail: when an invoice was issued and voided, its amounts before
// the total, its lines, its tax by jurisdiction, its payments, and the
// credit notes, refunds and chargebacks against it. Billing's
// "invoice detail and account ledger" design adds them to Invoice.status,
// and its account ledger is worked out from them.
//
// An invoice the invoice writer made has a StripeInvoice, which holds all
// of it (see projectWriterInvoiceDetail). Any other invoice gets the dates
// and amounts already read for it, and no lines, taxes or payments (see
// projectOpenMeterInvoiceDetail and projectStripeInvoiceDetail), so a
// refund or a chargeback on one of those isn't shown. Nothing
// here calls Stripe. docs/invoice-writer.md lists every field's source.

// writerDetail is what one pass over an account's invoices reads once to
// fill in the detail of those the invoice writer made. A nil one is an
// account with none.
type writerDetail struct {
	// stripeInvoices are the writer's StripeInvoices for the account, by
	// OpenMeter invoice id.
	stripeInvoices map[string]*stripev1alpha1.StripeInvoice
	// customChargePricing is the ServicePricing, in milo-system, a charge
	// without a catalog item is invoiced under.
	customChargePricing string

	// loadPaymentMethods reads paymentMethods, on first use: most invoices
	// name no payment method.
	loadPaymentMethods func(context.Context) (map[string]string, error)
	// paymentMethods are the names of the account's PaymentMethods, by the
	// id of the Stripe payment method behind each.
	paymentMethods map[string]string
	loaded         bool
}

// stripeInvoice is the StripeInvoice the writer made for OpenMeter invoice
// id, or nil when it didn't make one.
func (d *writerDetail) stripeInvoice(id string) *stripev1alpha1.StripeInvoice {
	if d == nil {
		return nil
	}
	return d.stripeInvoices[id]
}

// paymentMethodNames is paymentMethods, read the first time a payment
// names a Stripe payment method.
func (d *writerDetail) paymentMethodNames(ctx context.Context, payments []stripev1alpha1.StripeInvoicePayment) (map[string]string, error) {
	needed := false
	for _, p := range payments {
		if p.Method != nil && p.Method.StripePaymentMethodID != "" {
			needed = true
		}
	}
	if !needed || d.loaded || d.loadPaymentMethods == nil {
		return d.paymentMethods, nil
	}
	names, err := d.loadPaymentMethods(ctx)
	if err != nil {
		return nil, err
	}
	d.paymentMethods, d.loaded = names, true
	return names, nil
}

// readsStripeInvoices reports whether stripe-provider's StripeInvoice is
// served here: with the invoice writer on it must be, and without it the
// invoices it wrote earlier still have theirs.
func (r *BillingAccountReconciler) readsStripeInvoices() bool {
	return r.InvoiceWriter != nil || r.stripeInvoicesServed
}

// newWriterDetail lists the StripeInvoices the invoice writer made for the
// account: one read from the cache, for all of its invoices.
func (r *BillingAccountReconciler) newWriterDetail(ctx context.Context, account *billingv1alpha1.BillingAccount) (*writerDetail, error) {
	if !r.readsStripeInvoices() {
		return nil, nil
	}
	var list stripev1alpha1.StripeInvoiceList
	if err := r.List(ctx, &list, client.InNamespace(account.Namespace),
		client.MatchingLabels{StripeInvoiceAccountLabel: account.Name}); err != nil {
		return nil, fmt.Errorf("list the account's StripeInvoices: %w", err)
	}
	d := &writerDetail{
		stripeInvoices: make(map[string]*stripev1alpha1.StripeInvoice, len(list.Items)),
		loadPaymentMethods: func(ctx context.Context) (map[string]string, error) {
			return r.stripePaymentMethodNames(ctx, account)
		},
	}
	if r.InvoiceWriter != nil {
		d.customChargePricing = r.InvoiceWriter.CustomChargePricing
	}
	for i := range list.Items {
		si := &list.Items[i]
		if si.Spec.Purpose != stripev1alpha1.StripeInvoicePurposeInvoice || si.Spec.Source == nil ||
			si.Spec.Source.System != stripev1alpha1.StripeInvoiceSourceOpenMeter {
			continue
		}
		d.stripeInvoices[si.Spec.Source.InvoiceID] = si
	}
	return d, nil
}

// stripePaymentMethodNames maps the id of the Stripe payment method behind
// each of the account's PaymentMethods to the PaymentMethod's name. The link
// is the one resolveDefaultPaymentMethod follows for the default payment
// method: a StripePaymentMethod names its PaymentMethod in
// spec.paymentMethodRef and the Stripe payment method in status. Both kinds
// are watched, so these are two reads from the cache, however many payments
// the account's invoices have.
func (r *BillingAccountReconciler) stripePaymentMethodNames(ctx context.Context, account *billingv1alpha1.BillingAccount) (map[string]string, error) {
	var methods billingv1alpha1.PaymentMethodList
	if err := r.List(ctx, &methods, client.InNamespace(account.Namespace)); err != nil {
		return nil, fmt.Errorf("list PaymentMethods: %w", err)
	}
	accounts := map[string]bool{}
	for i := range methods.Items {
		if methods.Items[i].Spec.BillingAccountRef.Name == account.Name {
			accounts[methods.Items[i].Name] = true
		}
	}
	var stripeMethods stripev1alpha1.StripePaymentMethodList
	if err := r.List(ctx, &stripeMethods, client.InNamespace(account.Namespace)); err != nil {
		return nil, fmt.Errorf("list StripePaymentMethods: %w", err)
	}
	names := map[string]string{}
	for i := range stripeMethods.Items {
		spm := &stripeMethods.Items[i]
		if id, name := spm.Status.StripePaymentMethodID, spm.Spec.PaymentMethodRef.Name; id != "" && accounts[name] {
			names[id] = name
		}
	}
	return names, nil
}

// stripeInvoiceIssued reports whether Stripe has finalized the
// StripeInvoice, so its status is the issued invoice's.
func stripeInvoiceIssued(si *stripev1alpha1.StripeInvoice) bool {
	return si != nil && (si.Status.FinalizedAt != nil || si.Status.Number != "")
}

// projectInvoiceDetail fills in obj.Status's detail for OpenMeter's inv,
// after its phase and amounts are set: from the writer's StripeInvoice when
// it made one, else from what OpenMeter and inStripe already say.
func projectInvoiceDetail(
	ctx context.Context,
	obj *billingv1alpha1.Invoice,
	inv om.Invoice,
	inStripe *stripe.Invoice,
	detail *writerDetail,
) error {
	si := detail.stripeInvoice(inv.Id)
	if !stripeInvoiceIssued(si) {
		projectOpenMeterInvoiceDetail(&obj.Status, inv, inStripe)
		return nil
	}
	names, err := detail.paymentMethodNames(ctx, si.Status.Payments)
	if err != nil {
		return err
	}
	projectWriterInvoiceDetail(obj, inv, si, names, detail.customChargePricing)
	return nil
}

// projectWriterInvoiceDetail fills in the detail of an invoice the invoice
// writer made from its StripeInvoice, which stripe-provider keeps current
// with Stripe:
//
//	issuedAt                    status.finalizedAt
//	voidedAt, voidReason        status.voidedAt or markedUncollectibleAt, by status.state
//	subtotal, discount, tax,    the same in status
//	startingBalance
//	taxes                       status.taxes, with Stripe's reason mapped (see invoiceTaxReasons)
//	payments                    status.payments, with the account's PaymentMethod named
//	creditNotes, refunds,       the same in status
//	disputes
//	lines                       spec.lines joined with status.lines by key (see writerInvoiceLines)
//
// paymentMethods are the account's PaymentMethod names by Stripe payment
// method id. A field the StripeInvoice doesn't have yet keeps what it had.
func projectWriterInvoiceDetail(
	obj *billingv1alpha1.Invoice,
	inv om.Invoice,
	si *stripev1alpha1.StripeInvoice,
	paymentMethods map[string]string,
	customChargePricing string,
) {
	s := &obj.Status
	switch {
	case si.Status.FinalizedAt != nil:
		s.IssuedAt = si.Status.FinalizedAt.DeepCopy()
	case inv.IssuedAt != nil:
		s.IssuedAt = &metav1.Time{Time: *inv.IssuedAt}
	}

	// Stripe says whether the invoice was voided or written off. While it
	// says neither, the invoice is Void because OpenMeter says so.
	reason, at := billingv1alpha1.InvoiceVoidReasonVoided, si.Status.VoidedAt
	switch {
	case si.Status.State == stripev1alpha1.StripeInvoiceStateVoid:
	case si.Status.State == stripev1alpha1.StripeInvoiceStateUncollectible, inv.Status == om.InvoiceStatusUncollectible:
		reason, at = billingv1alpha1.InvoiceVoidReasonUncollectible, si.Status.MarkedUncollectibleAt
	case at == nil:
		at = metaTime(openMeterVoidedAt(inv))
	}
	setInvoiceVoid(s, reason, at)

	setAmount(&s.Subtotal, si.Status.Subtotal)
	setAmount(&s.Discount, si.Status.Discount)
	setAmount(&s.Tax, si.Status.Tax)
	s.StartingBalance = nonZeroAmount(si.Status.StartingBalance)
	// Stripe's total has the tax OpenMeter's leaves out. patchInvoiceStatus
	// takes it from Stripe's own invoice when that was read; this is the
	// same number when it wasn't.
	if strings.EqualFold(si.Spec.Currency, string(inv.Currency)) {
		setAmount(&s.Total, si.Status.Total)
	}

	s.Taxes = invoiceTaxes(si.Status.Taxes)
	s.Payments = invoicePayments(si.Status.Payments, paymentMethods)
	s.CreditNotes = invoiceCreditNotes(si.Status.CreditNotes)
	s.Refunds = invoiceRefunds(si.Status.Refunds)
	s.Disputes = invoiceDisputes(si.Status.Disputes)
	if lines, ok := writerInvoiceLines(si, inv, customChargePricing, obj.Namespace); ok {
		s.Lines = lines
	}
}

// projectOpenMeterInvoiceDetail fills in what's already known about an
// invoice the invoice writer didn't make, one OpenMeter's Stripe app wrote:
// when it was issued and voided, and OpenMeter's own subtotal, discount and
// tax, which its total is made of. It has no lines, taxes, payments, credit
// notes, refunds or disputes: the ledger takes amountPaid at paidAt as its
// one payment.
func projectOpenMeterInvoiceDetail(s *billingv1alpha1.InvoiceStatus, inv om.Invoice, inStripe *stripe.Invoice) {
	switch {
	case inv.IssuedAt != nil:
		s.IssuedAt = &metav1.Time{Time: *inv.IssuedAt}
	case inStripe != nil && inStripe.FinalizedAt != nil:
		s.IssuedAt = &metav1.Time{Time: *inStripe.FinalizedAt}
	}

	reason, at := billingv1alpha1.InvoiceVoidReasonVoided, openMeterVoidedAt(inv)
	switch {
	case inv.Status == om.InvoiceStatusUncollectible:
		reason, at = billingv1alpha1.InvoiceVoidReasonUncollectible, nil
		if inStripe != nil {
			at = inStripe.MarkedUncollectibleAt
		}
	case inStripe != nil && inStripe.VoidedAt != nil:
		at = inStripe.VoidedAt
	}
	setInvoiceVoid(s, reason, metaTime(at))

	// OpenMeter's total is its amount and charges (a minimum spend, say),
	// less discounts, plus tax.
	amount, err1 := decimal.NewFromString(inv.Totals.Amount)
	charges, err2 := decimal.NewFromString(orZero(inv.Totals.ChargesTotal))
	if err1 == nil && err2 == nil {
		s.Subtotal = amount.Add(charges).String()
		setAmount(&s.Discount, inv.Totals.DiscountsTotal)
		// OpenMeter works out no tax of its own: a zero is "not known".
		s.Tax = nonZeroAmount(inv.Totals.TaxesTotal)
	}
	if inStripe != nil && strings.EqualFold(inStripe.Currency, string(inv.Currency)) {
		s.StartingBalance = nonZeroAmount(stripe.FormatAmount(inStripe.StartingBalance, inStripe.Currency))
	}
}

// openMeterVoidedAt is when OpenMeter voided inv, or deleted it before it
// was issued; nil when it did neither.
func openMeterVoidedAt(inv om.Invoice) *time.Time {
	if inv.VoidedAt != nil {
		return inv.VoidedAt
	}
	return inv.DeletedAt
}

// projectStripeInvoiceDetail fills in what the list of the customer's
// Stripe invoices already says about one created in Stripe: when it was
// finalized and voided or written off, and its amounts. Stripe's own
// subtotal has the lines' discounts taken off already, so the subtotal
// before discounts is its total before tax with the discounts added back.
func projectStripeInvoiceDetail(s *billingv1alpha1.InvoiceStatus, inv *stripe.Invoice) {
	if inv.FinalizedAt != nil {
		s.IssuedAt = &metav1.Time{Time: *inv.FinalizedAt}
	}
	reason, at := billingv1alpha1.InvoiceVoidReasonVoided, inv.VoidedAt
	if inv.Status == stripe.InvoiceStatusUncollectible {
		reason, at = billingv1alpha1.InvoiceVoidReasonUncollectible, inv.MarkedUncollectibleAt
	}
	setInvoiceVoid(s, reason, metaTime(at))

	if inv.TotalExcludingTax != nil {
		s.Subtotal = stripe.FormatAmount(*inv.TotalExcludingTax+inv.Discount, inv.Currency)
		s.Discount = stripe.FormatAmount(inv.Discount, inv.Currency)
		s.Tax = stripe.FormatAmount(inv.Total-*inv.TotalExcludingTax, inv.Currency)
	}
	s.StartingBalance = nonZeroAmount(stripe.FormatAmount(inv.StartingBalance, inv.Currency))
}

// setInvoiceVoid sets voidedAt and voidReason on an invoice whose phase is
// already set: both on a Void invoice, neither on any other. A Void invoice
// whose time isn't known keeps the time it had for the same reason.
func setInvoiceVoid(s *billingv1alpha1.InvoiceStatus, reason billingv1alpha1.InvoiceVoidReason, at *metav1.Time) {
	if s.Phase != billingv1alpha1.InvoicePhaseVoid {
		s.VoidedAt, s.VoidReason = nil, ""
		return
	}
	switch {
	case at != nil:
		s.VoidedAt = at.DeepCopy()
	case s.VoidReason != reason:
		s.VoidedAt = nil
	}
	s.VoidReason = reason
}

// invoiceTaxReasons maps Stripe Tax's taxability reason, as stripe-provider
// passes it on, to billing's. It lists every value of the Stripe client's
// InvoiceTotalTaxTaxabilityReason (stripe-go v87); Stripe adds values as it
// supports new tax rules, and one that isn't here is Unknown.
var invoiceTaxReasons = map[string]billingv1alpha1.InvoiceTaxReason{
	"standard_rated": billingv1alpha1.InvoiceTaxReasonTaxed,
	// Shipping taxed at the weighted rate of the invoice's other lines.
	"proportionally_rated": billingv1alpha1.InvoiceTaxReasonTaxed,

	// Tax at a reduced rate, or on part of the amount.
	"reduced_rated":          billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_reduced_rated":  billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_standard_rated": billingv1alpha1.InvoiceTaxReasonReducedRate,
	"portion_product_exempt": billingv1alpha1.InvoiceTaxReasonReducedRate,
	"taxable_basis_reduced":  billingv1alpha1.InvoiceTaxReasonReducedRate,

	"zero_rated":             billingv1alpha1.InvoiceTaxReasonZeroRated,
	"reverse_charge":         billingv1alpha1.InvoiceTaxReasonReverseCharge,
	"customer_exempt":        billingv1alpha1.InvoiceTaxReasonCustomerExempt,
	"product_exempt":         billingv1alpha1.InvoiceTaxReasonProductExempt,
	"product_exempt_holiday": billingv1alpha1.InvoiceTaxReasonProductExempt,
	"not_collecting":         billingv1alpha1.InvoiceTaxReasonNotCollecting,
	"not_subject_to_tax":     billingv1alpha1.InvoiceTaxReasonNotSubjectToTax,

	// Stripe Tax has no answer for the place or the product.
	"not_available": billingv1alpha1.InvoiceTaxReasonUnknown,
	"not_supported": billingv1alpha1.InvoiceTaxReasonUnknown,
}

// invoiceTaxReason is billing's reason for Stripe's. Stripe giving none
// leaves it unset.
func invoiceTaxReason(stripeReason string) billingv1alpha1.InvoiceTaxReason {
	if stripeReason == "" {
		return ""
	}
	if reason, ok := invoiceTaxReasons[stripeReason]; ok {
		return reason
	}
	return billingv1alpha1.InvoiceTaxReasonUnknown
}

// The most entries Invoice.status takes.
const (
	maxInvoiceTaxes       = 50
	maxInvoicePayments    = 50
	maxInvoiceCreditNotes = 50
	maxInvoiceRefunds     = 50
	maxInvoiceDisputes    = 20
)

// What billing's schema takes for an amount, an amount that can't be
// negative, and a country.
var (
	amountPattern   = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
	unsignedPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	countryPattern  = regexp.MustCompile(`^[A-Z]{2}$`)
)

// invoiceTaxes is the StripeInvoice's tax breakdown as an Invoice's. An
// entry without a usable amount is left out, and a field billing's schema
// would refuse is left off: one bad value mustn't stop the invoice's status
// being written.
func invoiceTaxes(taxes []stripev1alpha1.StripeInvoiceTax) []billingv1alpha1.InvoiceTax {
	var out []billingv1alpha1.InvoiceTax
	for _, t := range taxes {
		if !amountPattern.MatchString(t.Amount) || len(out) == maxInvoiceTaxes {
			continue
		}
		tax := billingv1alpha1.InvoiceTax{
			Name:         truncate(t.Name, 128),
			Jurisdiction: truncate(t.Jurisdiction, 128),
			Amount:       t.Amount,
			Reason:       invoiceTaxReason(t.TaxabilityReason),
		}
		if country := strings.ToUpper(t.Country); countryPattern.MatchString(country) {
			tax.Country = country
		}
		if len(t.State) <= 8 {
			tax.State = t.State
		}
		if unsignedPattern.MatchString(t.Rate) {
			tax.Rate = t.Rate
		}
		setAmount(&tax.TaxableAmount, t.TaxableAmount)
		out = append(out, tax)
	}
	return out
}

// invoicePayments is the StripeInvoice's payments as an Invoice's, oldest
// first as stripe-provider lists them. A payment made with one of the
// account's PaymentMethods names it, through paymentMethods (PaymentMethod
// name by Stripe payment method id).
//
// stripe-provider lists one entry per Stripe invoice payment: a charge that
// fails and is then retried successfully is one entry that goes from Failed
// to Succeeded, not two.
func invoicePayments(payments []stripev1alpha1.StripeInvoicePayment, paymentMethods map[string]string) []billingv1alpha1.InvoicePayment {
	if len(payments) > maxInvoicePayments {
		payments = payments[len(payments)-maxInvoicePayments:]
	}
	var out []billingv1alpha1.InvoicePayment
	for _, p := range payments {
		status, ok := invoicePaymentStatuses[p.Status]
		if !ok || p.ID == "" || p.Time.IsZero() || !unsignedPattern.MatchString(p.Amount) {
			continue
		}
		payment := billingv1alpha1.InvoicePayment{
			ID:     truncate(p.ID, 253),
			Status: status,
			Amount: p.Amount,
			Time:   p.Time,
			// What the payer quoted with a bank transfer, or staff gave
			// when recording a payment made outside Stripe.
			Reference: truncate(p.Reference, 253),
		}
		if status == billingv1alpha1.InvoicePaymentStatusFailed {
			payment.FailureReason = billingv1alpha1.DeclineReason(p.FailureReason)
		}
		if m := p.Method; m != nil {
			method := &billingv1alpha1.InvoicePaymentMethod{
				Type:     invoicePaymentMethodType(m.Type),
				Brand:    truncate(m.Brand, 64),
				BankName: truncate(m.BankName, 128),
			}
			if len(m.Last4) <= 4 {
				method.Last4 = m.Last4
			}
			if name := paymentMethods[m.StripePaymentMethodID]; name != "" && m.StripePaymentMethodID != "" {
				method.PaymentMethodRef = &billingv1alpha1.InvoicePaymentMethodRef{Name: name}
			}
			payment.Method = method
		}
		out = append(out, payment)
	}
	return out
}

// invoicePaymentStatuses maps stripe-provider's payment status to
// billing's. They share their names.
var invoicePaymentStatuses = map[stripev1alpha1.StripeInvoicePaymentStatus]billingv1alpha1.InvoicePaymentStatus{
	stripev1alpha1.StripeInvoicePaymentStatusSucceeded: billingv1alpha1.InvoicePaymentStatusSucceeded,
	stripev1alpha1.StripeInvoicePaymentStatusFailed:    billingv1alpha1.InvoicePaymentStatusFailed,
	stripev1alpha1.StripeInvoicePaymentStatusPending:   billingv1alpha1.InvoicePaymentStatusPending,
	stripev1alpha1.StripeInvoicePaymentStatusCanceled:  billingv1alpha1.InvoicePaymentStatusCanceled,
}

// invoiceCreditNotes are the StripeInvoice's credit notes as an Invoice's,
// oldest first, voided ones included: the ledger takes a voided credit
// note off again. An entry billing's schema would refuse is left out.
func invoiceCreditNotes(notes []stripev1alpha1.StripeInvoiceCreditNote) []billingv1alpha1.InvoiceCreditNote {
	if len(notes) > maxInvoiceCreditNotes {
		notes = notes[len(notes)-maxInvoiceCreditNotes:]
	}
	var out []billingv1alpha1.InvoiceCreditNote
	for _, n := range notes {
		status, ok := invoiceCreditNoteStatuses[n.Status]
		if !ok || n.ID == "" || n.IssuedAt.IsZero() || !unsignedPattern.MatchString(n.Amount) {
			continue
		}
		note := billingv1alpha1.InvoiceCreditNote{
			ID:       truncate(n.ID, 253),
			Status:   status,
			Amount:   n.Amount,
			IssuedAt: n.IssuedAt,
			Reason:   invoiceCreditReason(n.Reason),
			Memo:     truncate(n.Memo, 500),
		}
		if len(n.Number) <= 64 {
			note.Number = n.Number
		}
		if status == billingv1alpha1.InvoiceCreditNoteStatusVoid {
			note.VoidedAt = n.VoidedAt.DeepCopy()
		}
		out = append(out, note)
	}
	return out
}

// invoiceRefunds are the StripeInvoice's refunds as an Invoice's, oldest
// first. creditNoteId is what tells the ledger a refund came with a credit
// note: one without leaves the invoice charged in full in Stripe, and the
// ledger takes it off the invoice itself.
func invoiceRefunds(refunds []stripev1alpha1.StripeInvoiceRefund) []billingv1alpha1.InvoiceRefund {
	if len(refunds) > maxInvoiceRefunds {
		refunds = refunds[len(refunds)-maxInvoiceRefunds:]
	}
	var out []billingv1alpha1.InvoiceRefund
	for _, r := range refunds {
		status, ok := invoiceRefundStatuses[r.Status]
		if !ok || r.ID == "" || r.Time.IsZero() || !unsignedPattern.MatchString(r.Amount) {
			continue
		}
		out = append(out, billingv1alpha1.InvoiceRefund{
			ID:           truncate(r.ID, 253),
			Status:       status,
			Amount:       r.Amount,
			Time:         r.Time,
			PaymentID:    truncate(r.PaymentID, 253),
			CreditNoteID: truncate(r.CreditNoteID, 253),
			Reason:       invoiceCreditReason(r.Reason),
		})
	}
	return out
}

// invoiceDisputes are the StripeInvoice's disputes as an Invoice's, oldest
// first: chargebacks, and inquiries that may become one.
func invoiceDisputes(disputes []stripev1alpha1.StripeInvoiceDispute) []billingv1alpha1.InvoiceDispute {
	if len(disputes) > maxInvoiceDisputes {
		disputes = disputes[len(disputes)-maxInvoiceDisputes:]
	}
	var out []billingv1alpha1.InvoiceDispute
	for _, d := range disputes {
		status, ok := invoiceDisputeStatuses[d.Status]
		if !ok || d.ID == "" || d.OpenedAt.IsZero() || !unsignedPattern.MatchString(d.Amount) {
			continue
		}
		out = append(out, billingv1alpha1.InvoiceDispute{
			ID:        truncate(d.ID, 253),
			Status:    status,
			Amount:    d.Amount,
			OpenedAt:  d.OpenedAt,
			ClosedAt:  d.ClosedAt.DeepCopy(),
			PaymentID: truncate(d.PaymentID, 253),
			// The bank's reason in Stripe's words: a display string.
			Reason: truncate(d.Reason, 64),
		})
	}
	return out
}

// stripe-provider's statuses for a credit note, a refund and a dispute, as
// billing's. They share their names.
var (
	invoiceCreditNoteStatuses = map[stripev1alpha1.StripeInvoiceCreditNoteStatus]billingv1alpha1.InvoiceCreditNoteStatus{
		stripev1alpha1.StripeInvoiceCreditNoteStatusIssued: billingv1alpha1.InvoiceCreditNoteStatusIssued,
		stripev1alpha1.StripeInvoiceCreditNoteStatusVoid:   billingv1alpha1.InvoiceCreditNoteStatusVoid,
	}
	invoiceRefundStatuses = map[stripev1alpha1.StripeInvoiceRefundStatus]billingv1alpha1.InvoiceRefundStatus{
		stripev1alpha1.StripeInvoiceRefundStatusSucceeded: billingv1alpha1.InvoiceRefundStatusSucceeded,
		stripev1alpha1.StripeInvoiceRefundStatusPending:   billingv1alpha1.InvoiceRefundStatusPending,
		stripev1alpha1.StripeInvoiceRefundStatusFailed:    billingv1alpha1.InvoiceRefundStatusFailed,
		stripev1alpha1.StripeInvoiceRefundStatusCanceled:  billingv1alpha1.InvoiceRefundStatusCanceled,
	}
	invoiceDisputeStatuses = map[stripev1alpha1.StripeInvoiceDisputeStatus]billingv1alpha1.InvoiceDisputeStatus{
		stripev1alpha1.StripeInvoiceDisputeStatusInquiry: billingv1alpha1.InvoiceDisputeStatusInquiry,
		stripev1alpha1.StripeInvoiceDisputeStatusOpen:    billingv1alpha1.InvoiceDisputeStatusOpen,
		stripev1alpha1.StripeInvoiceDisputeStatusWon:     billingv1alpha1.InvoiceDisputeStatusWon,
		stripev1alpha1.StripeInvoiceDisputeStatusLost:    billingv1alpha1.InvoiceDisputeStatusLost,
	}
	invoiceCreditReasons = map[stripev1alpha1.StripeInvoiceCreditReason]billingv1alpha1.InvoiceCreditReason{
		stripev1alpha1.StripeInvoiceCreditReasonDuplicate:             billingv1alpha1.InvoiceCreditReasonDuplicate,
		stripev1alpha1.StripeInvoiceCreditReasonFraudulent:            billingv1alpha1.InvoiceCreditReasonFraudulent,
		stripev1alpha1.StripeInvoiceCreditReasonOrderChange:           billingv1alpha1.InvoiceCreditReasonOrderChange,
		stripev1alpha1.StripeInvoiceCreditReasonProductUnsatisfactory: billingv1alpha1.InvoiceCreditReasonProductUnsatisfactory,
		stripev1alpha1.StripeInvoiceCreditReasonRequestedByCustomer:   billingv1alpha1.InvoiceCreditReasonRequestedByCustomer,
		stripev1alpha1.StripeInvoiceCreditReasonOther:                 billingv1alpha1.InvoiceCreditReasonOther,
	}
)

// invoiceCreditReason is billing's reason for a credit note or a refund. A
// reason billing doesn't have is Other, and none stays none.
func invoiceCreditReason(reason stripev1alpha1.StripeInvoiceCreditReason) billingv1alpha1.InvoiceCreditReason {
	if reason == "" {
		return ""
	}
	if mapped, ok := invoiceCreditReasons[reason]; ok {
		return mapped
	}
	return billingv1alpha1.InvoiceCreditReasonOther
}

// invoicePaymentMethodType maps stripe-provider's payment method type to
// billing's; one billing doesn't have is Other.
func invoicePaymentMethodType(t stripev1alpha1.StripeInvoicePaymentMethodType) billingv1alpha1.InvoicePaymentMethodType {
	switch t {
	case stripev1alpha1.StripeInvoicePaymentMethodCard:
		return billingv1alpha1.InvoicePaymentMethodCard
	case stripev1alpha1.StripeInvoicePaymentMethodBankAccount:
		return billingv1alpha1.InvoicePaymentMethodBankAccount
	case stripev1alpha1.StripeInvoicePaymentMethodBankTransfer:
		return billingv1alpha1.InvoicePaymentMethodBankTransfer
	case stripev1alpha1.StripeInvoicePaymentMethodOutOfBand:
		return billingv1alpha1.InvoicePaymentMethodOutOfBand
	}
	return billingv1alpha1.InvoicePaymentMethodOther
}

// writerInvoiceLines are the invoice's lines: each of the StripeInvoice's
// spec lines, in order, with Stripe's amounts for it from the status line
// with the same key.
//
//	description, quantity, unitAmount, period   the spec line
//	amount                                      Stripe's amount less its discount
//	discount, tax                               the status line
//	taxCode                                     the status line's, else the spec line's own
//	source                                      see writerLineSource
//
// A StripeInvoice line's amount is before discounts and tax, in spec and in
// status alike; billing's is after discounts and before tax, so the line's
// discount is taken off, as it is for a preview (see succeedFromStripe).
//
// ok is false when Stripe's amounts for a line are missing: the lines are
// then left as they were, rather than listed short of the subtotal.
func writerInvoiceLines(si *stripev1alpha1.StripeInvoice, inv om.Invoice, customChargePricing, namespace string) ([]billingv1alpha1.InvoiceLine, bool) {
	amounts := make(map[string]stripev1alpha1.StripeInvoiceLineStatus, len(si.Status.Lines))
	for _, l := range si.Status.Lines {
		amounts[l.Key] = l
	}
	openMeterLines := map[string]om.InvoiceLine{}
	if inv.Lines != nil {
		for _, l := range *inv.Lines {
			openMeterLines[l.Id] = l
		}
	}

	out := make([]billingv1alpha1.InvoiceLine, 0, len(si.Spec.Lines))
	for _, l := range si.Spec.Lines {
		got, ok := amounts[l.Key]
		if !ok || got.Amount == "" {
			return nil, false
		}
		amount, err := subtract(got.Amount, got.Discount)
		if err != nil {
			return nil, false
		}
		line := billingv1alpha1.InvoiceLine{
			Key: l.Key,
			InvoiceRequestLine: billingv1alpha1.InvoiceRequestLine{
				Description: truncate(l.Description, 512),
				Amount:      amount,
			},
			Source:  writerLineSource(l, openMeterLines, customChargePricing, namespace),
			TaxCode: got.TaxCode,
		}
		// A charge with no service period is billed for an instant.
		if l.Period.End.After(l.Period.Start.Time) {
			line.Period = &billingv1alpha1.InvoicePeriod{Start: l.Period.Start, End: l.Period.End}
		}
		if unsignedPattern.MatchString(l.Quantity) {
			line.Quantity = l.Quantity
		}
		setAmount(&line.UnitAmount, l.UnitAmount)
		setAmount(&line.Discount, got.Discount)
		setAmount(&line.Tax, got.Tax)
		// stripe-provider records the code a line was written with, and
		// can't for an invoice finalized before it did. The line's own
		// override is known either way.
		if line.TaxCode == "" && l.Tax != nil {
			line.TaxCode = l.Tax.Code
		}
		if len(line.TaxCode) > 64 {
			line.TaxCode = ""
		}
		out = append(out, line)
	}
	return out, true
}

// writerLineSource is what a line the invoice writer built bills, worked
// out from what the writer had when it built it, which the StripeInvoice
// and OpenMeter's invoice both still hold:
//
//   - A staff charge is a line whose metadata names its Charge
//     (chargeWriterLine sets it). Its pricing is left off when it's the
//     custom charge pricing, which stands in for a charge with none.
//   - Any other line is one of the detailed lines of the OpenMeter line its
//     metadata names (usageWriterLines), and that line's price says which:
//     the Offer mapping gives a OneTime or Recurring pricing a flat price and
//     a Usage pricing a unit or tiered one on a feature.
//
// Nothing is added to the lines for this: their metadata goes to Stripe,
// and a finalized StripeInvoice's lines can't change. A line whose OpenMeter
// line isn't on the invoice has no source rather than a guessed one.
func writerLineSource(l stripev1alpha1.StripeInvoiceLine, openMeterLines map[string]om.InvoiceLine, customChargePricing, namespace string) *billingv1alpha1.InvoiceLineSource {
	pricing := &billingv1alpha1.ChargeServicePricingRef{Name: l.ServicePricingRef.Name, Namespace: l.ServicePricingRef.Namespace}
	if pricing.Name == "" {
		pricing = nil
	}

	if ref := l.Metadata[lineMetadataCharge]; ref != "" {
		source := &billingv1alpha1.InvoiceLineSource{Type: billingv1alpha1.InvoiceLineSourceCharge}
		if ns, name, ok := strings.Cut(ref, "/"); ok && ns == namespace && name != "" {
			source.ChargeRef = &billingv1alpha1.InvoiceChargeRef{Name: name}
		}
		custom := pricing != nil && customChargePricing != "" && pricing.Name == customChargePricing &&
			(pricing.Namespace == "" || pricing.Namespace == billingv1alpha1.DefaultServicePricingNamespace)
		if !custom {
			source.ServicePricingRef = pricing
		}
		return source
	}

	line, ok := openMeterLines[l.Metadata[lineMetadataOpenMeterLine]]
	if !ok {
		return nil
	}
	source := &billingv1alpha1.InvoiceLineSource{Type: billingv1alpha1.InvoiceLineSourceFee, ServicePricingRef: pricing}
	if openMeterLineIsUsage(line) {
		source.Type = billingv1alpha1.InvoiceLineSourceUsage
	}
	return source
}

// openMeterLineIsUsage reports whether an OpenMeter invoice line bills
// metered usage rather than a fixed fee: its rate card's price isn't flat.
// A line that carries no price is usage when it has a feature, which a
// flat fee never has.
func openMeterLineIsUsage(line om.InvoiceLine) bool {
	price, feature := line.Price, line.FeatureKey
	if rc := line.RateCard; rc != nil {
		if rc.Price != nil {
			price = rc.Price
		}
		if rc.FeatureKey != nil {
			feature = rc.FeatureKey
		}
	}
	if price != nil {
		if kind, err := price.Discriminator(); err == nil && kind != "" {
			return kind != string(om.FlatPriceWithPaymentTermTypeFlat)
		}
	}
	return feature != nil && *feature != ""
}

// setAmount sets *field to a decimal string billing's schema takes, and
// leaves it as it is for anything else.
func setAmount(field *string, amount string) {
	if amountPattern.MatchString(amount) {
		*field = amount
	}
}

// nonZeroAmount is amount when it's a decimal string other than zero, and
// "" otherwise, for a field that's left unset when there's nothing to say.
func nonZeroAmount(amount string) string {
	if !amountPattern.MatchString(amount) || isZero(amount) {
		return ""
	}
	return amount
}

func metaTime(t *time.Time) *metav1.Time {
	if t == nil {
		return nil
	}
	return &metav1.Time{Time: *t}
}
