// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	om "github.com/openmeterio/openmeter/api/client/go"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
	"go.miloapis.com/openmeter-provider/internal/stripe"
)

// InvoiceKeyAnnotation stores the OpenMeter invoice id on the Milo Invoice
// it was projected from. It is the projection's identity: an existing Milo
// Invoice is matched to its OpenMeter invoice by this annotation, not by
// name (see invoiceName). Mirrors amberflo-provider's
// invoice.InvoiceKeyAnnotation.
const InvoiceKeyAnnotation = "openmeter.miloapis.com/invoiceId"

// InvoiceDocumentFetchedAtAnnotation records when status.documentUri was
// last read from Stripe (RFC 3339), so it is read again before it expires.
const InvoiceDocumentFetchedAtAnnotation = "openmeter.miloapis.com/documentUriFetchedAt"

// documentURIRefreshAfter is how old status.documentUri may get before it
// is read from Stripe again. Stripe expires an invoice's link 30 days after
// its due date, but guarantees a link read through the API works for at
// least 10 days, so reading it again within a week keeps it working for as
// long as the invoice exists.
const documentURIRefreshAfter = 7 * 24 * time.Hour

// StripeInvoiceKeyAnnotation stores the id of the Stripe invoice a Milo
// Invoice is for: the invoice OpenMeter issued in Stripe, or, on an Invoice
// without InvoiceKeyAnnotation, one staff created in Stripe themselves,
// which it is then the projection's identity for (see
// reconcileStripeInvoices).
const StripeInvoiceKeyAnnotation = "openmeter.miloapis.com/stripeInvoiceId"

// StripeInvoiceNumberAnnotation stores the Stripe invoice's number, the one
// printed on it and the customer quotes, so staff can find it in Stripe.
const StripeInvoiceNumberAnnotation = "openmeter.miloapis.com/stripeInvoiceNumber"

// StripeInvoices reads the accounts' invoices from Stripe and writes the
// Milo invoice's name onto them (*stripe.Invoices).
type StripeInvoices interface {
	HostedInvoiceURL(ctx context.Context, stripeInvoiceID string) (string, error)
	ListCustomerInvoices(ctx context.Context, customerID string) ([]stripe.Invoice, error)
	SetInvoiceMetadata(ctx context.Context, stripeInvoiceID string, metadata map[string]string) error
	LatestPaymentAttempt(ctx context.Context, inv stripe.Invoice) (*stripe.PaymentAttempt, error)
}

// Invoice Ready condition reasons this provider sets besides the phase
// names (billing documents Paid and CurrencyMismatch).
const (
	invoiceReasonCurrencyMismatch = "CurrencyMismatch"
	// invoiceReasonNotFoundInOpenMeter: the OpenMeter invoice a Milo
	// Invoice was projected from is no longer listed for the customer,
	// not even among deleted invoices. The phase is left as it was.
	invoiceReasonNotFoundInOpenMeter = "NotFoundInOpenMeter"
)

// mapInvoiceStatus translates an OpenMeter invoice status into a Milo
// InvoicePhase, and reports whether an invoice in that status is projected
// into Milo at all.
//
// Billing defines Open as "issued and payment outstanding", so nothing is
// projected before OpenMeter has issued the invoice: gathering (pending
// lines), draft (still editable, may be deleted), and issuing (finalizing
// with the invoicing app; can still fail and be deleted) are skipped, as
// is delete (a deletion in progress — only pre-issue invoices can be
// deleted). From issued onward:
//
//	issued, payment_processing → Open
//	overdue                    → PastDue
//	paid                       → Paid
//	voided                     → Void
//	uncollectible              → Void
//
// uncollectible is written off: OpenMeter has stopped collecting it, which
// is what billing's Void means ("no longer collectible"). PastDue — the
// previous mapping — would keep the account's InvoicingReady condition
// False forever (billing picks the newest Open/Paid/PastDue invoice and
// reports PastDue for it), with nothing left that could ever clear it.
// Unlike a voided invoice, an uncollectible one still reports its unpaid
// balance as amountDue (see invoiceAmounts), so the write-off stays
// visible.
//
// A deleted invoice (status deleted, or deletedAt set) is handled before
// this mapping: see reconcileInvoices.
func mapInvoiceStatus(status om.InvoiceStatus) (billingv1alpha1.InvoicePhase, bool) {
	switch status {
	case om.InvoiceStatusIssued, om.InvoiceStatusPaymentProcessing:
		return billingv1alpha1.InvoicePhaseOpen, true
	case om.InvoiceStatusOverdue:
		return billingv1alpha1.InvoicePhasePastDue, true
	case om.InvoiceStatusPaid:
		return billingv1alpha1.InvoicePhasePaid, true
	case om.InvoiceStatusVoided, om.InvoiceStatusUncollectible:
		return billingv1alpha1.InvoicePhaseVoid, true
	default: // gathering, draft, issuing, delete, and anything newer
		return "", false
	}
}

// maxInvoiceNameLength is the Kubernetes object name limit (DNS-1123
// subdomain).
const maxInvoiceNameLength = 253

// invoiceNameHashLength is how many hex characters of the invoice id's
// SHA-256 the name carries: 40 bits, so a collision between two invoices
// of one account in one month is not a practical concern (and is detected
// rather than silently merged — see createInvoice).
const invoiceNameHashLength = 10

// invoiceName builds the deterministic Milo Invoice name for one OpenMeter
// invoice: `<billing-account>-<YYYY>-<MM>-<hash>`.
//
// Billing names invoices `<billing-account>-<year>-<month>` so that
// creation is idempotent. That pattern assumes one invoice per account per
// month, which OpenMeter does not guarantee — progressive billing (on by
// default), a subscription ending or changing mid-period, or a void and
// reissue all produce several invoices for one month. Collapsing them onto
// one object either hid all but one of them or let spec.period (immutable)
// describe a different invoice than status. So each OpenMeter invoice gets
// its own Invoice, keeping billing's prefix for readability and sorting and
// appending a short stable hash of the OpenMeter invoice id, which keeps
// creation idempotent (the same invoice always maps to the same name) and
// never renames anything. YYYY-MM is the period start (or, for an invoice
// without a period, its creation time) in UTC.
//
// Objects created under the earlier `<billing-account>-<YYYY>-<MM>`
// scheme keep being updated: projections are matched by
// InvoiceKeyAnnotation, not by name.
//
// The name is capped at maxInvoiceNameLength by shortening the account
// prefix. Uniqueness does not depend on the prefix — the hash is of the
// globally unique OpenMeter invoice id.
func invoiceName(accountName string, inv om.Invoice) string {
	return invoiceObjectName(accountName, invoicePeriodStart(inv), inv.Id)
}

// invoiceObjectName is invoiceName for an invoice with id whose period
// starts at start.
func invoiceObjectName(accountName string, start time.Time, id string) string {
	t := start.UTC()
	sum := sha256.Sum256([]byte(id))
	suffix := fmt.Sprintf("-%04d-%02d-%s", t.Year(), int(t.Month()), hex.EncodeToString(sum[:])[:invoiceNameHashLength])
	prefix := accountName
	if len(prefix)+len(suffix) > maxInvoiceNameLength {
		prefix = strings.TrimRight(prefix[:maxInvoiceNameLength-len(suffix)], "-.")
	}
	return prefix + suffix
}

// invoiceBillingPeriod is the billing period inv is for, as OpenMeter's
// half-open [from, to).
//
// OpenMeter widens an invoice's own period to cover every line's service
// period, so a staff-added charge for last month or next year would
// stretch it far past the billing period (a weekly invoice once read 1
// October 2026 to 1 January 2028). So when inv's lines were fetched, the
// period is the span of the lines OpenMeter manages (its subscription's
// and its own), leaving out manual lines, which are charges. A contract's
// catch-up line, which charges its first days before its subscription
// started, starts the period when it ends where one of those lines starts:
// the first invoice is then from the contract's start. A catch-up swept
// onto a later invoice doesn't stretch that one back. An invoice
// with only manual lines on it, such as a charge invoiced on its own, is
// for the moment it was issued, as an invoice created in Stripe is. Lines
// keep their own service periods, which are what Stripe reads.
//
// When lines weren't fetched, or inv has none, it's inv.Period. ok is false
// when there's no period at all.
func invoiceBillingPeriod(inv om.Invoice) (from, to time.Time, ok bool) {
	if inv.Lines != nil {
		lines := openmeter.LineItems(inv)
		found := false
		starts := map[int64]bool{}
		for _, line := range lines {
			if line.ManagedBy == om.InvoiceLineManagedByManual {
				continue
			}
			if !found || line.Period.From.Before(from) {
				from = line.Period.From
			}
			if !found || line.Period.To.After(to) {
				to = line.Period.To
			}
			starts[line.Period.From.Truncate(time.Second).Unix()] = true
			found = true
		}
		if found {
			for _, line := range lines {
				if line.ManagedBy == om.InvoiceLineManagedByManual &&
					lineMetadata(line.Metadata)[openmeter.CatchUpMetadataKey] != "" &&
					starts[line.Period.To.Truncate(time.Second).Unix()] && line.Period.From.Before(from) {
					from = line.Period.From
				}
			}
			return from, to, true
		}
		if len(lines) > 0 {
			at := inv.CreatedAt
			if inv.IssuedAt != nil {
				at = *inv.IssuedAt
			}
			return at, at, true
		}
	}
	if inv.Period != nil {
		return inv.Period.From, inv.Period.To, true
	}
	return time.Time{}, time.Time{}, false
}

// invoicePeriodStart is the start of inv's billing period (see
// invoiceBillingPeriod), or its creation time when it has none (an invoice
// without line items).
func invoicePeriodStart(inv om.Invoice) time.Time {
	if from, _, ok := invoiceBillingPeriod(inv); ok {
		return from
	}
	return inv.CreatedAt
}

// invoicePeriod converts inv's billing period (see invoiceBillingPeriod) to
// Milo's InvoicePeriod.
//
// OpenMeter periods are half-open — Period.To is exclusive (the next
// period starts at exactly that instant) — while Milo's period.end is
// documented as inclusive. The inclusive end is the last representable
// instant before To at the precision the field is stored with: metav1.Time
// serializes to whole seconds, so it is To minus one nanosecond, truncated
// to the second (one second before a whole-second To). A period shorter
// than that (or an invoice without a period, which uses its creation time
// for both ends) keeps end == start, satisfying the CRD's
// `self.start <= self.end` rule.
func invoicePeriod(inv om.Invoice) billingv1alpha1.InvoicePeriod {
	start := invoicePeriodStart(inv).Truncate(time.Second)
	end := start
	if _, to, ok := invoiceBillingPeriod(inv); ok {
		if last := to.Add(-time.Nanosecond).Truncate(time.Second); last.After(start) {
			end = last
		}
	}
	return billingv1alpha1.InvoicePeriod{
		Start: metav1.NewTime(start),
		End:   metav1.NewTime(end),
	}
}

// reconcileInvoices projects OpenMeter's invoices for the customer onto Milo
// Invoices: one Invoice per issued OpenMeter invoice (see invoiceName and
// mapInvoiceStatus), plus closing out projections whose invoice was deleted.
// Mirrors amberflo-provider's invoice.Syncer.Upsert, adapted to OpenMeter's
// status model. A failure on one invoice does not stop the others; the
// failures are joined and returned to the caller for classification the
// same way an EnsureCustomer failure would be. An empty invoice list is a
// healthy "NoInvoicesYet" state, not an error.
//
// openMeterCustomerID is OpenMeter's internal customer id (the Id field on
// the om.Customer EnsureCustomer returned in Reconcile) — ListInvoices'
// Customers filter requires it, same caveat as
// UpsertBillingProfileCustomerOverride.
func (r *BillingAccountReconciler) reconcileInvoices(
	ctx context.Context,
	account *billingv1alpha1.BillingAccount,
	openMeterCustomerID openmeter.CustomerID,
) error {
	invoices, err := r.OpenMeterClient.ListInvoicesIncludingDeleted(ctx, openMeterCustomerID)
	if err != nil {
		return fmt.Errorf("list invoices: %w", err)
	}
	projected, stripeOnly, err := r.projectedInvoices(ctx, account)
	if err != nil {
		return err
	}
	// The StripeInvoices the invoice writer made, which hold the detail of
	// its invoices. Without them nothing is projected this pass: an
	// invoice read without its StripeInvoice would lose its lines, taxes
	// and payments until the next.
	detail, err := r.newWriterDetail(ctx, account)
	if err != nil {
		return err
	}
	// The account's invoices as Stripe has them: OpenMeter's, with what
	// Stripe knows and OpenMeter doesn't (credit notes, partial payments),
	// and those staff created in Stripe. Without them (no Stripe customer
	// yet, or Stripe failing) OpenMeter's invoices are still projected.
	var errs []error
	stripeInvoices, listedInStripe, err := r.listStripeInvoices(ctx, account)
	if err != nil {
		errs = append(errs, err)
	}
	stripeByID := make(map[string]*stripe.Invoice, len(stripeInvoices))
	for i := range stripeInvoices {
		stripeByID[stripeInvoices[i].ID] = &stripeInvoices[i]
	}

	// Oldest first, so the Invoices' creation order follows OpenMeter's when
	// several are created in one pass (billing picks the account's latest
	// Invoice by creationTimestamp).
	sort.SliceStable(invoices, func(i, j int) bool {
		if !invoices[i].CreatedAt.Equal(invoices[j].CreatedAt) {
			return invoices[i].CreatedAt.Before(invoices[j].CreatedAt)
		}
		return invoices[i].Id < invoices[j].Id
	})

	listed := make(map[string]bool, len(invoices))
	for _, inv := range invoices {
		listed[inv.Id] = true
		existing := projected[inv.Id]
		inStripe := stripeByID[openMeterStripeInvoiceID(inv)]

		if openmeter.IsInvoiceDeleted(inv) {
			// Only invoices that were never issued can be deleted, so this
			// only finds a projection made by an earlier version that
			// projected drafts. Close it out instead of leaving it Open.
			if existing != nil {
				if err := r.patchInvoiceStatus(ctx, existing, account, inv, nil, detail); err != nil {
					errs = append(errs, fmt.Errorf("close out Invoice for deleted invoice %s: %w", inv.Id, err))
				}
			}
			continue
		}
		if _, ok := mapInvoiceStatus(inv.Status); !ok {
			continue
		}

		if existing != nil {
			err = r.patchInvoiceStatus(ctx, existing, account, inv, inStripe, detail)
		} else {
			err = r.createInvoice(ctx, account, inv, invoiceName(account.Name, inv), inStripe, detail)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("upsert invoice %s: %w", inv.Id, err))
		}
	}

	for id, obj := range projected {
		if listed[id] {
			continue
		}
		if err := r.markInvoiceNotFound(ctx, obj, id); err != nil {
			errs = append(errs, err)
		}
	}

	if listedInStripe {
		errs = append(errs, r.reconcileStripeInvoices(ctx, account, invoices, stripeInvoices, stripeOnly)...)
	}
	return errors.Join(errs...)
}

// openMeterStripeInvoiceID is the id of the Stripe invoice OpenMeter issued
// inv as, or "" before it has one.
func openMeterStripeInvoiceID(inv om.Invoice) string {
	if inv.ExternalIds == nil || inv.ExternalIds.Invoicing == nil {
		return ""
	}
	return *inv.ExternalIds.Invoicing
}

// projectedInvoices returns this account's existing Milo Invoices: those
// projected from OpenMeter keyed by the OpenMeter invoice id on their
// InvoiceKeyAnnotation, and those projected from invoices created in Stripe
// keyed by the Stripe invoice id on their StripeInvoiceKeyAnnotation.
// Invoices with neither annotation were not written by this provider and
// are ignored. Should two carry the same id (not something this provider
// creates), the one with the lexicographically smallest name wins,
// deterministically.
func (r *BillingAccountReconciler) projectedInvoices(
	ctx context.Context,
	account *billingv1alpha1.BillingAccount,
) (fromOpenMeter, fromStripe map[string]*billingv1alpha1.Invoice, err error) {
	var list billingv1alpha1.InvoiceList
	if err := r.List(ctx, &list, client.InNamespace(account.Namespace)); err != nil {
		return nil, nil, fmt.Errorf("list Invoices: %w", err)
	}
	fromOpenMeter = make(map[string]*billingv1alpha1.Invoice)
	fromStripe = make(map[string]*billingv1alpha1.Invoice)
	for i := range list.Items {
		obj := &list.Items[i]
		if obj.Spec.BillingAccountRef.Name != account.Name {
			continue
		}
		out, id := fromOpenMeter, obj.Annotations[InvoiceKeyAnnotation]
		if id == "" {
			out, id = fromStripe, obj.Annotations[StripeInvoiceKeyAnnotation]
		}
		if id == "" {
			continue
		}
		if current, ok := out[id]; ok && current.Name < obj.Name {
			continue
		}
		out[id] = obj
	}
	return fromOpenMeter, fromStripe, nil
}

func (r *BillingAccountReconciler) createInvoice(
	ctx context.Context,
	account *billingv1alpha1.BillingAccount,
	inv om.Invoice,
	name string,
	inStripe *stripe.Invoice,
	detail *writerDetail,
) error {
	obj := &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: account.Namespace,
			Annotations: map[string]string{
				InvoiceKeyAnnotation: inv.Id,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: billingv1alpha1.GroupVersion.String(),
				Kind:       "BillingAccount",
				Name:       account.Name,
				UID:        account.UID,
				// Non-controller: BillingAccount deletion must not be
				// blocked by still-existing invoices; GC still cascades
				// when the BillingAccount itself is deleted. Matches
				// amberflo-provider's invoice ownership contract.
				Controller:         ptr.To(false),
				BlockOwnerDeletion: ptr.To(false),
			}},
		},
		Spec: billingv1alpha1.InvoiceSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account.Name},
			// Set from this invoice only, and never changed afterwards
			// (spec.period is immutable).
			Period: invoicePeriod(inv),
		},
	}

	if err := r.Create(ctx, obj); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create Invoice %s/%s: %w", account.Namespace, name, err)
		}
		// Race with a concurrent reconcile (or a stale cache): re-fetch and
		// patch status — but only if it is this invoice's projection.
		var existing billingv1alpha1.Invoice
		if getErr := r.Get(ctx, types.NamespacedName{Name: name, Namespace: account.Namespace}, &existing); getErr != nil {
			return fmt.Errorf("create race re-get Invoice %s/%s: %w", account.Namespace, name, getErr)
		}
		if got := existing.Annotations[InvoiceKeyAnnotation]; got != inv.Id {
			return fmt.Errorf("invoice %s maps to Invoice %s/%s, which already projects invoice %q",
				inv.Id, account.Namespace, name, got)
		}
		return r.patchInvoiceStatus(ctx, &existing, account, inv, inStripe, detail)
	}
	return r.patchInvoiceStatus(ctx, obj, account, inv, inStripe, detail)
}

// invoiceAmounts returns the Milo amountPaid/amountDue for an invoice in
// phase with total, from OpenMeter alone (see stripeInvoiceAmounts for what
// Stripe adds). OpenMeter reports no partial payments, so:
//
//	Paid                          → paid total, due 0
//	Void from voided (or deleted) → paid 0, due 0 — nothing is owed
//	Void from uncollectible       → paid 0, due total — written off, but
//	                                the unpaid balance stays visible
//	Open, PastDue                 → paid 0, due total
func invoiceAmounts(inv om.Invoice, phase billingv1alpha1.InvoicePhase) (paid, due string) {
	total := inv.Totals.Total
	switch {
	case phase == billingv1alpha1.InvoicePhasePaid:
		return total, "0"
	case phase == billingv1alpha1.InvoicePhaseVoid && inv.Status != om.InvoiceStatusUncollectible:
		return "0", "0"
	default:
		return "0", total
	}
}

// patchInvoiceStatus projects inv onto obj.status, with the amounts Stripe
// has for it when inStripe, its Stripe invoice, is known, and the detail of
// its StripeInvoice when the invoice writer made it (detail; see
// invoice_detail.go). Spec is immutable
// and never touched here. This provider is the sole writer of
// Invoice.status (see the CRD's own doc comment: "Populated exclusively by
// the invoicing provider"), so a plain read-modify-write is safe — unlike
// BillingAccount.status, which billing's own controller also writes.
func (r *BillingAccountReconciler) patchInvoiceStatus(
	ctx context.Context,
	obj *billingv1alpha1.Invoice,
	account *billingv1alpha1.BillingAccount,
	inv om.Invoice,
	inStripe *stripe.Invoice,
	detail *writerDetail,
) error {
	now := time.Now()
	documentURI, refreshed := r.invoiceDocumentURI(ctx, obj, inv, inStripe, now)

	annotations := map[string]string{InvoiceKeyAnnotation: inv.Id}
	if refreshed {
		annotations[InvoiceDocumentFetchedAtAnnotation] = now.UTC().Format(time.RFC3339)
	}
	addStripeInvoiceAnnotations(annotations, inStripe)
	attemptEvent, attempts := r.paymentAttemptEvent(ctx, obj, inStripe, detail.stripeInvoice(inv.Id))
	if attempts != "" {
		annotations[PaymentAttemptsReportedAnnotation] = attempts
	}
	if err := r.patchInvoiceAnnotations(ctx, obj, annotations); err != nil {
		return err
	}
	// The attempt is stored now, so record it whatever happens to the
	// status write; it goes after the status events, which come first on
	// the timeline.
	if attemptEvent != nil {
		defer recordInvoiceEvents(r.Recorder, obj, *attemptEvent)
	}

	statusBase := obj.DeepCopy()
	projectInvoiceStatus(obj, account, inv, now)
	switch paid, due, ok := stripeInvoiceAmounts(inv, inStripe); {
	case ok:
		obj.Status.AmountPaid, obj.Status.AmountDue = paid, due
	case inStripe == nil && obj.Annotations[StripeInvoiceKeyAnnotation] != "" &&
		obj.Status.Phase == statusBase.Status.Phase:
		// Stripe couldn't be read this time: keep the amounts it last gave
		// rather than fall back to OpenMeter's until the next sync.
		obj.Status.AmountPaid, obj.Status.AmountDue = statusBase.Status.AmountPaid, statusBase.Status.AmountDue
	}
	if due, ok := stripeInvoiceDueDate(inv, inStripe, obj, statusBase); ok {
		obj.Status.DueDate = due
	}
	// OpenMeter works out no tax for an invoice the invoice writer wrote,
	// so its total leaves tax out: Stripe's, once the invoice is issued
	// there, is what the customer is billed.
	if r.InvoiceWriter.wrote(inv) && inStripe != nil && inStripe.Number != "" &&
		strings.EqualFold(inStripe.Currency, string(inv.Currency)) {
		obj.Status.Total = stripe.FormatAmount(inStripe.Total, inStripe.Currency)
	}
	if err := projectInvoiceDetail(ctx, obj, inv, inStripe, detail); err != nil {
		return fmt.Errorf("project the detail of Invoice %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	if refreshed {
		obj.Status.DocumentURI = documentURI
	}
	// The number printed on the Stripe invoice, which the customer quotes.
	// Stripe gives it when the invoice is finalized; a draft has none.
	if number := obj.Annotations[StripeInvoiceNumberAnnotation]; number != "" {
		obj.Status.Number = number
	}
	if err := r.Status().Patch(ctx, obj, client.MergeFrom(statusBase)); err != nil {
		return fmt.Errorf("patch Invoice status %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	recordInvoiceEvents(r.Recorder, obj, invoiceStatusEvents(obj, statusBase.Status,
		inv.Status == om.InvoiceStatusUncollectible)...)
	return nil
}

// stripeInvoiceDueDate returns the due date to project for OpenMeter's inv,
// and whether to use it instead of OpenMeter's. The Stripe invoice's due
// date is the one printed on what the customer receives, and the one staff
// change; OpenMeter keeps the date it issued with. When Stripe couldn't be
// read this time, the date it last gave is kept rather than falling back to
// OpenMeter's until the next sync, as for the amounts.
func stripeInvoiceDueDate(
	inv om.Invoice,
	inStripe *stripe.Invoice,
	obj, before *billingv1alpha1.Invoice,
) (*metav1.Time, bool) {
	if openmeter.IsInvoiceDeleted(inv) || obj.Status.Phase == billingv1alpha1.InvoicePhaseVoid {
		return nil, false
	}
	switch {
	case inStripe != nil && inStripe.DueDate != nil:
		return &metav1.Time{Time: *inStripe.DueDate}, true
	case inStripe == nil && obj.Annotations[StripeInvoiceKeyAnnotation] != "" && before.Status.DueDate != nil:
		return before.Status.DueDate, true
	}
	return nil, false
}

// patchInvoiceAnnotations sets annotations on obj, when any differ.
func (r *BillingAccountReconciler) patchInvoiceAnnotations(
	ctx context.Context,
	obj *billingv1alpha1.Invoice,
	annotations map[string]string,
) error {
	if needsAnnotations(obj, annotations) {
		base := obj.DeepCopy()
		if obj.Annotations == nil {
			obj.Annotations = map[string]string{}
		}
		for k, v := range annotations {
			obj.Annotations[k] = v
		}
		if err := r.Patch(ctx, obj, client.MergeFrom(base)); err != nil {
			return fmt.Errorf("patch Invoice metadata %s/%s: %w", obj.Namespace, obj.Name, err)
		}
	}
	return nil
}

// addStripeInvoiceAnnotations adds the Stripe invoice's id and, once it is
// finalized, its number.
func addStripeInvoiceAnnotations(annotations map[string]string, inStripe *stripe.Invoice) {
	if inStripe == nil {
		return
	}
	annotations[StripeInvoiceKeyAnnotation] = inStripe.ID
	if inStripe.Number != "" {
		annotations[StripeInvoiceNumberAnnotation] = inStripe.Number
	}
}

// stripeInvoiceAmounts returns amountPaid/amountDue for OpenMeter's inv from
// its Stripe invoice, which is where it's paid and where staff credit it:
// Stripe counts partial payments and credit notes, OpenMeter neither. It's
// only used while the two agree on where the invoice stands (both open,
// both paid, or both uncollectible), so a webhook OpenMeter hasn't
// processed yet never pairs one's phase with the other's amounts. Totals
// stay OpenMeter's.
func stripeInvoiceAmounts(inv om.Invoice, inStripe *stripe.Invoice) (paid, due string, ok bool) {
	if inStripe == nil || !strings.EqualFold(inStripe.Currency, string(inv.Currency)) {
		return "", "", false
	}
	paid = stripe.FormatAmount(inStripe.AmountPaid, inStripe.Currency)
	remaining := stripe.FormatAmount(inStripe.AmountRemaining, inStripe.Currency)
	phase, _ := mapInvoiceStatus(inv.Status)
	switch {
	case inStripe.Status == stripe.InvoiceStatusOpen &&
		(phase == billingv1alpha1.InvoicePhaseOpen || phase == billingv1alpha1.InvoicePhasePastDue):
		return paid, remaining, true
	case inStripe.Status == stripe.InvoiceStatusUncollectible && inv.Status == om.InvoiceStatusUncollectible:
		return paid, remaining, true
	case inStripe.Status == stripe.InvoiceStatusPaid && phase == billingv1alpha1.InvoicePhasePaid:
		return paid, "0", true
	}
	return "", "", false
}

func needsAnnotations(obj *billingv1alpha1.Invoice, want map[string]string) bool {
	for k, v := range want {
		if obj.Annotations[k] != v {
			return true
		}
	}
	return false
}

// invoiceDocumentURI reads the link to inv's Stripe invoice for
// status.documentUri when obj has none yet or it is due for a refresh (see
// documentURIRefreshAfter), and reports whether it read one. OpenMeter
// renders no invoice document and keeps only the Stripe invoice's id, so the
// link comes from Stripe: its hosted invoice page, where the customer can
// view the invoice, download its PDF and pay it. inStripe, when the
// account's invoices were listed from Stripe, already has it.
//
// A failure only leaves the current link in place, to be retried on the next
// sync: a missing link must not hold up the invoice's status.
func (r *BillingAccountReconciler) invoiceDocumentURI(
	ctx context.Context,
	obj *billingv1alpha1.Invoice,
	inv om.Invoice,
	inStripe *stripe.Invoice,
	now time.Time,
) (string, bool) {
	stripeInvoiceID := openMeterStripeInvoiceID(inv)
	if openmeter.IsInvoiceDeleted(inv) || stripeInvoiceID == "" || !documentURIDue(obj, now) {
		return "", false
	}
	if inStripe != nil {
		return inStripe.HostedInvoiceURL, inStripe.HostedInvoiceURL != ""
	}

	uri, err := r.Stripe.HostedInvoiceURL(ctx, stripeInvoiceID)
	switch {
	case err != nil:
		log.FromContext(ctx).Error(err, "reading the invoice's Stripe link failed; keeping the current one",
			"invoice", obj.Name, "stripeInvoice", stripeInvoiceID)
		return "", false
	case uri == "":
		// Still a draft in Stripe.
		return "", false
	}
	return uri, true
}

// documentURIDue reports whether obj has no link yet or its link is due for
// a refresh (see documentURIRefreshAfter).
func documentURIDue(obj *billingv1alpha1.Invoice, now time.Time) bool {
	if obj.Status.DocumentURI == "" {
		return true
	}
	fetchedAt, err := time.Parse(time.RFC3339, obj.Annotations[InvoiceDocumentFetchedAtAnnotation])
	return err != nil || now.Sub(fetchedAt) >= documentURIRefreshAfter
}

// projectInvoiceStatus writes inv's state onto obj.Status. now is only used
// for paidAt when OpenMeter gives no usable timestamp. status.documentUri is
// not OpenMeter's; see invoiceDocumentURI.
func projectInvoiceStatus(obj *billingv1alpha1.Invoice, account *billingv1alpha1.BillingAccount, inv om.Invoice, now time.Time) {
	phase, ok := mapInvoiceStatus(inv.Status)
	deleted := openmeter.IsInvoiceDeleted(inv)
	if deleted {
		phase = billingv1alpha1.InvoicePhaseVoid
	} else if !ok {
		// Not projectable (never reached for a status reconcileInvoices
		// skips); leave the status as it is.
		return
	}

	obj.Status.Phase = phase
	obj.Status.CurrencyCode = string(inv.Currency)
	obj.Status.Total = inv.Totals.Total
	obj.Status.AmountPaid, obj.Status.AmountDue = invoiceAmounts(inv, phase)
	obj.Status.ObservedGeneration = obj.Generation

	obj.Status.DueDate = nil
	if inv.DueAt != nil && !deleted {
		obj.Status.DueDate = &metav1.Time{Time: *inv.DueAt}
	}

	// OpenMeter has no "paid at" timestamp. The invoice's updatedAt at the
	// first observation of Paid is the closest proxy (the transition to
	// paid is what last updated it); it is recorded once and kept, since
	// updatedAt moves on with any later change to the invoice.
	switch {
	case phase != billingv1alpha1.InvoicePhasePaid:
		obj.Status.PaidAt = nil
	case obj.Status.PaidAt == nil:
		paidAt := inv.UpdatedAt
		if paidAt.IsZero() {
			paidAt = now
		}
		obj.Status.PaidAt = &metav1.Time{Time: paidAt}
	}

	ready := metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionTrue,
		Reason:             string(phase),
		Message:            fmt.Sprintf("Invoice projected from OpenMeter with status %s", inv.Status),
		ObservedGeneration: obj.Generation,
	}
	switch {
	case deleted:
		ready.Message = "Invoice was deleted in OpenMeter before it was issued"
	case inv.Status == om.InvoiceStatusUncollectible:
		ready.Message = "Invoice marked uncollectible in OpenMeter (written off); amountDue is the unpaid balance"
	}
	if inv.Currency != "" && account.Spec.CurrencyCode != "" && string(inv.Currency) != account.Spec.CurrencyCode {
		ready.Status = metav1.ConditionFalse
		ready.Reason = invoiceReasonCurrencyMismatch
		ready.Message = fmt.Sprintf(
			"invoice currency %q does not match BillingAccount currency %q",
			inv.Currency, account.Spec.CurrencyCode,
		)
	}
	apimeta.SetStatusCondition(&obj.Status.Conditions, ready)
}

// markInvoiceNotFound records that obj's OpenMeter invoice is no longer
// listed for the customer at all — not even with deleted invoices
// included. That is not evidence the invoice is void (the customer may
// have been replaced, for instance), so the phase and amounts are left
// untouched and only the Ready condition says the projection is stale.
func (r *BillingAccountReconciler) markInvoiceNotFound(ctx context.Context, obj *billingv1alpha1.Invoice, invoiceID string) error {
	statusBase := obj.DeepCopy()
	apimeta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type:               billingv1alpha1.InvoiceConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             invoiceReasonNotFoundInOpenMeter,
		Message:            fmt.Sprintf("OpenMeter invoice %s is no longer listed for this billing account's customer", invoiceID),
		ObservedGeneration: obj.Generation,
	})
	if err := r.Status().Patch(ctx, obj, client.MergeFrom(statusBase)); err != nil {
		return fmt.Errorf("patch Invoice status %s/%s: %w", obj.Namespace, obj.Name, err)
	}
	return nil
}
