// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/finalizer"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	om "github.com/openmeterio/openmeter/api/client/go"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

const (
	// CustomerLinkFinalizer blocks deletion of a BillingAccount until the
	// matching OpenMeter customer has been deleted (or a 404 confirms it is
	// already gone). Shares the openmeter.miloapis.com domain with
	// MeterFinalizer so operators can grep a single prefix.
	CustomerLinkFinalizer = "openmeter.miloapis.com/customer-link"

	// billingAccountControllerName is the controller label value used for
	// the SetupWithManager "Named" call.
	billingAccountControllerName = "billingaccount"

	// ForceDeleteAnnotation is the ops escape hatch for a BillingAccount
	// whose deletion is stuck behind customerLinkFinalizer (e.g. OpenMeter
	// keeps rejecting a cleanup step with a permanent error, or invoices
	// will never be settled). Set to "true" on a deleting account, it makes
	// the finalizer release without the rest of the teardown: the customer,
	// its subject keys and its invoices are left in place and have to be
	// cleaned up by hand. One thing is still done, best effort: its
	// subscriptions are canceled.
	ForceDeleteAnnotation = "openmeter.miloapis.com/force-delete"

	// BillingProfileFinalizer is the finalizer the provider put on every
	// BillingAccount while it kept a billing profile for each. It's taken
	// off: OpenMeter no longer invoices, so the profiles are left as they
	// are.
	BillingProfileFinalizer = "openmeter.miloapis.com/billing-profile"

	// customerNameMaxLength is OpenMeter's limit on a customer name (1-256
	// characters in api/openapi.yaml's CustomerCreate/CustomerReplaceUpdate;
	// enforced as a rune count by the request validator).
	customerNameMaxLength = 256
)

// Event reasons specific to BillingAccount. The generic ones (Synced,
// SyncFailed, Deleted, DeleteFailed) are shared with MeterDefinition.
const (
	// EventReasonWaitingForInvoices: deletion is waiting for outstanding
	// OpenMeter invoices to be paid, voided or marked uncollectible.
	// Emitted when the set of outstanding invoices changes, not every poll.
	EventReasonWaitingForInvoices = "WaitingForInvoices"
	// EventReasonForceDeleted: ForceDeleteAnnotation released the finalizer
	// without any OpenMeter cleanup.
	EventReasonForceDeleted = "ForceDeleted"

	// finalizerReasonWaitingForSubscriptions is the FinalizerWaitingError
	// reason while the customer still has a live subscription.
	finalizerReasonWaitingForSubscriptions = "WaitingForSubscriptions"
)

// FinalizerWaitingError reports that a finalizer cannot finish YET, for a
// reason expected to resolve on its own (an invoice being paid, a
// subscription ending, another finalizer finishing first) — as opposed to a
// failure. Any finalizer registered on BillingAccountReconciler.Finalizers
// can return one (directly or wrapped with %w); Reconcile requeues after
// RequeueAfter without returning an error, so waiting doesn't show up as
// error logs, error backoff, or failure metrics.
//
// That only applies when EVERY error from Finalizers.Finalize is a
// FinalizerWaitingError: if any finalizer fails for real in the same pass,
// the aggregate is returned as an error so the failure isn't masked by a
// sibling that happens to be waiting. With several waiting finalizers the
// shortest RequeueAfter wins.
type FinalizerWaitingError struct {
	// Reason is a short CamelCase label for what is being waited on (e.g.
	// "WaitingForInvoices"), used in logs.
	Reason string
	// RequeueAfter is when to check again. Zero means transientRequeueAfter.
	RequeueAfter time.Duration
	// Err describes the condition in detail. May be nil.
	Err error
}

// NewFinalizerWaiting returns a *FinalizerWaitingError; see its doc.
func NewFinalizerWaiting(reason string, after time.Duration, cause error) error {
	return &FinalizerWaitingError{Reason: reason, RequeueAfter: after, Err: cause}
}

// Error implements error.
func (e *FinalizerWaitingError) Error() string {
	if e.Err == nil {
		return "waiting: " + e.Reason
	}
	return fmt.Sprintf("waiting: %s: %v", e.Reason, e.Err)
}

// Unwrap exposes the cause so errors.Is/As still see through it.
func (e *FinalizerWaitingError) Unwrap() error {
	return e.Err
}

// finalizerWaitRequeue reports whether err — typically the aggregate from
// finalizer.Finalizers.Finalize — consists ENTIRELY of FinalizerWaitingErrors,
// and if so the shortest RequeueAfter among them.
func finalizerWaitRequeue(err error) (time.Duration, []string, bool) {
	waits, ok := collectFinalizerWaits(err, nil)
	if !ok || len(waits) == 0 {
		return 0, nil, false
	}
	var after time.Duration
	reasons := make([]string, 0, len(waits))
	for _, w := range waits {
		reasons = append(reasons, w.Reason)
		if w.RequeueAfter > 0 && (after == 0 || w.RequeueAfter < after) {
			after = w.RequeueAfter
		}
	}
	if after == 0 {
		after = transientRequeueAfter
	}
	return after, reasons, true
}

// collectFinalizerWaits walks err's tree. Every leaf must be (or be wrapped
// around) a *FinalizerWaitingError, which is not descended into; ok is false
// as soon as any branch ends in something else. Aggregates (Finalizers'
// kerrors.Aggregate, which has no Unwrap) and errors.Join trees are walked
// member by member, so one waiting member can't vouch for a failing one the
// way a plain errors.As over the whole aggregate would.
func collectFinalizerWaits(err error, acc []*FinalizerWaitingError) ([]*FinalizerWaitingError, bool) {
	if err == nil {
		return acc, true
	}
	if w, ok := err.(*FinalizerWaitingError); ok {
		return append(acc, w), true
	}
	var members []error
	switch e := err.(type) {
	case kerrors.Aggregate:
		members = e.Errors()
	case interface{ Unwrap() []error }:
		members = e.Unwrap()
	default:
		next := errors.Unwrap(err)
		if next == nil {
			return nil, false
		}
		return collectFinalizerWaits(next, acc)
	}
	if len(members) == 0 {
		return nil, false
	}
	for _, m := range members {
		var ok bool
		if acc, ok = collectFinalizerWaits(m, acc); !ok {
			return nil, false
		}
	}
	return acc, true
}

// notices remembers the last message reported per key, so a condition that
// persists across reconciles is reported (event + log) once, and again only
// when it changes — instead of on every pass. In-memory only: after a
// restart each persisting condition is reported once more. The zero value
// is ready to use.
type notices struct {
	mu   sync.Mutex
	last map[string]string
}

// changed records msg under key and reports whether it differs from the
// previously recorded message (true the first time a key is seen).
func (n *notices) changed(key, msg string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.last == nil {
		n.last = map[string]string{}
	}
	if prev, ok := n.last[key]; ok && prev == msg {
		return false
	}
	n.last[key] = msg
	return true
}

// forget drops key, so the condition is reported again if it comes back.
func (n *notices) forget(key string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.last, key)
}

// forgetPrefix drops every key starting with prefix.
func (n *notices) forgetPrefix(prefix string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for k := range n.last {
		if strings.HasPrefix(k, prefix) {
			delete(n.last, k)
		}
	}
}

// BillingAccountReconciler reconciles a billing.miloapis.com/v1alpha1
// BillingAccount into an OpenMeter customer via the openmeter.Client. Usage
// is attributed to the customer (its key is the account's UID), and the usage
// API server reads it from there. State surfacing happens via Kubernetes
// Events: the reconciler does NOT write to BillingAccount.status, which
// billing's own controller owns.
//
// OpenMeter doesn't invoice: billing builds and sends every invoice, so the
// customer carries no billing profile, Stripe customer or payment terms.
type BillingAccountReconciler struct {
	client.Client

	// OpenMeterClient is the typed wrapper around the OpenMeter REST API.
	// Shared with MeterDefinitionReconciler at startup.
	OpenMeterClient openmeter.Client

	// Recorder emits Kubernetes events onto reconciled BillingAccounts.
	Recorder record.EventRecorder

	// Finalizers manages CustomerLinkFinalizer's add-on-create and
	// remove-after-cleanup bookkeeping (see SetupWithManager, and
	// customerLinkFinalizer's Finalize method for the cleanup itself).
	Finalizers finalizer.Finalizers

	// Log is the reconciler-scoped logger. Each Reconcile call derives a
	// per-reconcile logger with account/namespace/customerKey values.
	Log logr.Logger

	// notices de-duplicates per-account SyncFailed events and records the
	// last synced fingerprint behind the Synced event. Keyed by
	// "<namespace>/<name>/<kind>".
	notices notices
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingaccounts,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=billingaccounts/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile runs a single sync iteration for a BillingAccount.
func (r *BillingAccountReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("account", req.Name, "namespace", req.Namespace)

	var account billingv1alpha1.BillingAccount
	if err := r.Get(ctx, req.NamespacedName, &account); err != nil {
		if apierrors.IsNotFound(err) {
			r.notices.forgetPrefix(noticePrefix(req.NamespacedName))
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get BillingAccount")
		return ctrl.Result{}, err
	}

	customerKey := openmeter.CustomerKey(account.UID)
	logger = logger.WithValues("uid", account.UID, "customerKey", customerKey)

	if controllerutil.RemoveFinalizer(&account, BillingProfileFinalizer) {
		if err := r.Update(ctx, &account); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{}, nil
	}

	// Run finalizers: adds the finalizers if absent (and not being deleted),
	// or — if being deleted — runs each registered Finalize and drops the
	// ones that succeed.
	//
	// Persist BEFORE returning any error. Finalizers.Finalize runs *every*
	// registered finalizer and can come back with both "finalizer A
	// succeeded and was removed from the object" and "finalizer B failed".
	// Returning early on the error would throw away A's removal, so A's
	// remote cleanup would be re-run on every retry until B finally
	// succeeds — harmless (the deletes are idempotent) but it re-issues
	// remote calls and re-emits Deleted events indefinitely, which is
	// exactly what was observed when billingProfileFinalizer was wedged.
	finalizeResult, finalizeErr := r.Finalizers.Finalize(ctx, &account)
	if finalizeResult.Updated {
		if err := r.Update(ctx, &account); err != nil {
			switch {
			case apierrors.IsConflict(err):
				logger.Info("conflict persisting finalizer change; requeueing")
				return ctrl.Result{Requeue: true}, nil
			case apierrors.IsNotFound(err):
				// Our finalizer was the last one; the object is gone.
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, fmt.Errorf("persisting finalizer change: %w", err)
		}
	}
	if finalizeErr != nil {
		// Waiting (on invoices being paid, subscriptions ending, a sibling
		// finalizer) is not a failure: requeue quietly. Only when nothing
		// else in the aggregate failed — see FinalizerWaitingError.
		if after, reasons, ok := finalizerWaitRequeue(finalizeErr); ok {
			logger.Info("finalizers waiting; requeueing", "waitingOn", reasons, "requeueAfter", after.String())
			return ctrl.Result{RequeueAfter: after}, nil
		}
		return ctrl.Result{}, fmt.Errorf("running finalizers: %w", finalizeErr)
	}
	if finalizeResult.Updated {
		return ctrl.Result{}, nil
	}

	if !account.DeletionTimestamp.IsZero() {
		logger.Info("BillingAccount is being deleted, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	// Usage is attributed by customer key (the submission consumer sets
	// each event's subject to the account UID), so the account's project
	// bindings play no part in the customer.
	desired := desiredCustomerFromAccount(&account, customerKey)

	customer, err := r.OpenMeterClient.EnsureCustomer(ctx, desired)
	if err != nil {
		return r.handleOpenMeterCustomerError(&account, "EnsureCustomer", err)
	}
	// A later failure is reported again, even with the same message.
	r.notices.forget(noticePrefix(req.NamespacedName) + EventReasonSyncFailed)

	// Synced is reported on the first successful sync this process sees for
	// the account, and afterwards only when the synced state actually
	// changed. billing's own status writes re-run this reconcile constantly;
	// emitting on every pass buried the events that matter.
	fingerprint := customer.Id + "|" + customer.UpdatedAt.UTC().Format(time.RFC3339Nano)
	if r.notices.changed(noticePrefix(req.NamespacedName)+EventReasonSynced, fingerprint) {
		logger.Info("reconciled billing account")
		if r.Recorder != nil {
			// customerKey (not the response's Customer.Key) — it is always
			// exactly desired.Key by construction, and this avoids a
			// nil-pointer deref if a response somehow came back without it.
			r.Recorder.Eventf(&account, "Normal", EventReasonSynced,
				"OpenMeter customer %s synced", customerKey)
		}
	} else {
		logger.V(1).Info("billing account already in sync")
	}
	return ctrl.Result{}, nil
}

// noticePrefix is the per-account key prefix for BillingAccountReconciler's
// notices.
func noticePrefix(nn types.NamespacedName) string {
	return nn.String() + "/"
}

// handleOpenMeterCustomerError emits a SyncFailed event and returns the
// error for controller-runtime to log, count and retry with backoff.
// Mirrors handleOpenMeterError in meterdefinition_controller.go (and reuses
// its event-reason constants), specialized to BillingAccount.
//
// The event is emitted only when the failure changes, not on every retry:
// controller-runtime already logs each attempt, and a persistent failure
// would otherwise add a Warning event per backoff step.
func (r *BillingAccountReconciler) handleOpenMeterCustomerError(
	account *billingv1alpha1.BillingAccount,
	operation string,
	err error,
) (ctrl.Result, error) {
	prefix := noticePrefix(types.NamespacedName{Namespace: account.Namespace, Name: account.Name})
	// Forgetting the last synced state makes the next successful pass
	// report Synced again, so recovering from a failure is visible.
	r.notices.forget(prefix + EventReasonSynced)
	msg := fmt.Sprintf("%s: %v", syncReason(err), err)
	if r.notices.changed(prefix+EventReasonSyncFailed, msg) && r.Recorder != nil {
		r.Recorder.Event(account, "Warning", EventReasonSyncFailed, msg)
	}
	return ctrl.Result{}, fmt.Errorf("OpenMeter %s: %w", operation, err)
}

// desiredCustomerFromAccount translates a BillingAccount into the
// openmeter-client DesiredCustomer shape.
//
// Key is string(account.UID) — stable across renames and guaranteed unique
// cluster-wide regardless of namespace (Kubernetes UIDs are server-assigned
// and unique across the whole cluster, unlike metadata.name), mirroring
// amberflo-provider's customerId convention.
//
// Name follows BillingContactInfo.BusinessName's own documented convention
// ("the provider controller maps this onto its Customer.name field... When
// unset, [ContactInfo.]Name is used instead"): BusinessName, else
// ContactInfo.Name, else "namespace/name" as a guaranteed-non-empty fallback
// (OpenMeter requires Name; a brand-new account may have neither set yet).
// BillingAccount is namespaced, so metadata.name alone is only unique within
// its namespace — two different orgs could each have an account named
// "acme"; qualifying the fallback with the namespace keeps their OpenMeter
// customers distinguishable by name. BusinessName/ContactInfo.Name don't
// need this: they're operator-authored values chosen to be human-meaningful
// on their own.
func desiredCustomerFromAccount(
	account *billingv1alpha1.BillingAccount,
	customerKey openmeter.CustomerKey,
) openmeter.DesiredCustomer {
	desired := openmeter.DesiredCustomer{
		Key:      customerKey,
		Name:     account.Namespace + "/" + account.Name,
		Currency: account.Spec.CurrencyCode,
	}
	if ci := account.Spec.ContactInfo; ci != nil {
		desired.Email = ci.Email
		if ci.Name != "" {
			desired.Name = ci.Name
		}
		if ci.BusinessName != "" {
			desired.Name = ci.BusinessName
		}
		if ci.Address != nil {
			desired.Address = &openmeter.Address{
				Country:    ci.Address.Country,
				Line1:      ci.Address.Line1,
				Line2:      ci.Address.Line2,
				City:       ci.Address.City,
				Region:     ci.Address.Region,
				PostalCode: ci.Address.PostalCode,
			}
		}
	}
	desired.Name = truncateCustomerName(desired.Name)
	return desired
}

// truncateCustomerName fits name within OpenMeter's customerNameMaxLength
// (counted in runes, like the server's validator), so an over-long name is
// never a permanent 400 on every reconcile. Only the namespace/name fallback
// can realistically exceed it (a namespace of up to 63 characters plus a
// name of up to 253); BusinessName/ContactInfo.Name are capped at 256 by
// the CRD. A truncated name ends in "~" plus 8 hex characters of the full
// name's SHA-256, so it is deterministic (no update loop) and two long names
// sharing a prefix still come out different.
func truncateCustomerName(name string) string {
	if utf8.RuneCountInString(name) <= customerNameMaxLength {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "~" + hex.EncodeToString(sum[:])[:8]
	runes := []rune(name)
	return string(runes[:customerNameMaxLength-utf8.RuneCountInString(suffix)]) + suffix
}

// SetupWithManager registers the reconciler with mgr.
func (r *BillingAccountReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("openmeter-provider") //nolint:staticcheck // SA1019: GetEventRecorder (events/v1) is a larger migration.
	}
	if r.Log.GetSink() == nil {
		r.Log = mgr.GetLogger().WithName("billingaccount-controller")
	}

	r.Finalizers = finalizer.NewFinalizers()
	if err := r.Finalizers.Register(CustomerLinkFinalizer, &customerLinkFinalizer{
		OpenMeterClient: r.OpenMeterClient,
		Recorder:        r.Recorder,
	}); err != nil {
		return fmt.Errorf("registering finalizer: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named(billingAccountControllerName).
		For(&billingv1alpha1.BillingAccount{}).
		Complete(r)
}

// customerLinkFinalizer tears down the OpenMeter customer for a BillingAccount
// being deleted. Registered under CustomerLinkFinalizer via
// finalizer.Finalizers (see SetupWithManager); the pkg/finalizer helper
// handles the add-on-create / remove-after-cleanup bookkeeping, and the
// caller persists via a plain client.Update. Kubernetes' optimistic
// concurrency control (resourceVersion) already rejects a stale write with
// a 409 rather than silently overwriting a concurrent writer's changes, so
// no Server-Side Apply dance is needed for the finalizer itself.
//
// Unlike amberflo-provider — which defaults to soft-disabling via traits,
// because Amberflo has no native customer soft-delete — this ends in a
// DeleteCustomer. OpenMeter customers carry their own deletedAt marker and
// key-based lookups already exclude soft-deleted records (see
// openmeter.client.GetCustomer's doc comment), so a hard DELETE here is the
// correct end state. ForceDeleteAnnotation is the escape hatch for when the
// teardown can't complete.
type customerLinkFinalizer struct {
	OpenMeterClient openmeter.Client
	Recorder        record.EventRecorder

	// notices de-duplicates WaitingForInvoices events, keyed by account UID.
	notices notices
}

// Finalize tears down the account's OpenMeter customer, in an order that
// matters:
//
//  1. Cancel every live subscription and confirm none is left. The provider
//     no longer makes subscriptions, but a customer may still have one from
//     before billing built every invoice. While a subscription is live, OpenMeter keeps
//     adding gathering lines and — with progressive billing, its default —
//     each pending-lines pass below would cut yet another small invoice.
//     OpenMeter also refuses steps 3 and 4 while one is active.
//  2. Invoice the pending lines (and drop zero-total drafts) via
//     PrepareInvoicesForCustomerDeletion. This has to precede step 3: a new
//     invoice snapshots the customer's CURRENT subject keys to compute
//     usage (billing/service/gatheringinvoicependinglines.go → the invoice
//     row's customer usage attribution), so releasing them first would bill
//     the final period's usage as zero.
//  3. Release the customer's subject keys. Only customers created before
//     usage was attributed by customer key carry any (their projects'
//     "projects/<name>"); dropping them once the final invoice is cut keeps
//     a customer that may wait weeks on unpaid invoices from holding
//     subjects it no longer bills.
//  4. Wait for outstanding invoices — a FinalizerWaitingError, polled every
//     permanentRequeueAfter, with a WaitingForInvoices event only when the
//     set of outstanding invoices changes — then delete the customer.
//
// Each step is idempotent, so a retry simply re-walks them. 404s from
// OpenMeter are treated as "already gone". Real failures keep the finalizer
// in place and return the error, so controller-runtime's rate-limited
// backoff retries it.
func (f *customerLinkFinalizer) Finalize(ctx context.Context, obj client.Object) (finalizer.Result, error) {
	account, ok := obj.(*billingv1alpha1.BillingAccount)
	if !ok {
		return finalizer.Result{}, fmt.Errorf("customerLinkFinalizer: object is not a BillingAccount (%T)", obj)
	}
	customerKey := openmeter.CustomerKey(account.UID)
	logger := log.FromContext(ctx).WithValues("customerKey", customerKey)
	invoicesNoticeKey := string(account.UID)

	if account.Annotations[ForceDeleteAnnotation] == "true" {
		// Annotations are writable by whoever can edit the account, so the
		// escape hatch must never leave a subscription running for a deleted
		// account: canceling is attempted first, best effort.
		if err := f.OpenMeterClient.CancelSubscriptions(ctx, customerKey); err != nil {
			logger.Error(err, "force-delete: canceling subscriptions failed; releasing anyway")
		}
		logger.Info("force-delete annotation set; releasing the finalizer without the remaining OpenMeter cleanup",
			"annotation", ForceDeleteAnnotation)
		f.event(account, "Warning", EventReasonForceDeleted, fmt.Sprintf(
			"%s=true: finalizer released after a best-effort subscription cancel; customer %s (its subject keys and invoices) is left in OpenMeter and must be cleaned up by hand",
			ForceDeleteAnnotation, customerKey))
		f.notices.forget(invoicesNoticeKey)
		return finalizer.Result{}, nil
	}

	customer, err := f.OpenMeterClient.GetCustomer(ctx, customerKey)
	switch {
	case errors.Is(err, openmeter.ErrCustomerNotFound):
		logger.Info("OpenMeter customer already gone")
		f.notices.forget(invoicesNoticeKey)
		return finalizer.Result{}, nil
	case err != nil:
		return finalizer.Result{}, f.failed(logger, account, "get customer", err)
	}
	customerID := openmeter.CustomerID(customer.Id)

	// 1. Subscriptions.
	if err := f.OpenMeterClient.CancelSubscriptions(ctx, customerKey); err != nil {
		return finalizer.Result{}, f.failed(logger, account, "cancel subscriptions", err)
	}
	subs, err := f.OpenMeterClient.ListSubscriptions(ctx, customerKey)
	switch {
	case errors.Is(err, openmeter.ErrCustomerNotFound):
		logger.Info("OpenMeter customer already gone")
		f.notices.forget(invoicesNoticeKey)
		return finalizer.Result{}, nil
	case err != nil:
		return finalizer.Result{}, f.failed(logger, account, "list subscriptions", err)
	}
	if live := liveSubscriptionIDs(subs); len(live) > 0 {
		logger.Info("waiting for canceled subscriptions to end before tearing down the customer", "subscriptions", live)
		return finalizer.Result{}, NewFinalizerWaiting(finalizerReasonWaitingForSubscriptions, transientRequeueAfter,
			fmt.Errorf("subscriptions still live: %s", strings.Join(live, ", ")))
	}

	// 2. Pending lines → invoices. ErrInvoicesOutstanding is only reported
	// after the pending lines were invoiced, so it doesn't stop step 3.
	prepareErr := f.OpenMeterClient.PrepareInvoicesForCustomerDeletion(ctx, customerID)
	if prepareErr != nil && !errors.Is(prepareErr, openmeter.ErrInvoicesOutstanding) {
		return finalizer.Result{}, f.failed(logger, account, "prepare invoices for customer deletion", prepareErr)
	}

	// 3. Subject keys.
	if err := f.OpenMeterClient.ReleaseCustomerSubjects(ctx, customerKey); err != nil {
		return finalizer.Result{}, f.failed(logger, account, "release subject keys", err)
	}

	// 4. Outstanding invoices, then the customer itself.
	if prepareErr != nil {
		logger.Info("waiting for outstanding invoices before deleting the customer", "invoices", prepareErr.Error())
		if f.notices.changed(invoicesNoticeKey, prepareErr.Error()) {
			f.event(account, "Normal", EventReasonWaitingForInvoices,
				fmt.Sprintf("OpenMeter customer %s is deleted once its invoices are settled: %v", customerKey, prepareErr))
		}
		return finalizer.Result{}, NewFinalizerWaiting(EventReasonWaitingForInvoices, permanentRequeueAfter, prepareErr)
	}
	if err := f.OpenMeterClient.DeleteCustomer(ctx, customerKey); err != nil {
		return finalizer.Result{}, f.failed(logger, account, "delete customer", err)
	}

	f.notices.forget(invoicesNoticeKey)
	logger.Info("OpenMeter customer deleted")
	f.event(account, "Normal", EventReasonDeleted, fmt.Sprintf("OpenMeter customer %s deleted", customerKey))
	return finalizer.Result{}, nil
}

// failed logs and reports a failed teardown step, and returns the error
// (annotated with the step) for the caller to return.
func (f *customerLinkFinalizer) failed(logger logr.Logger, account *billingv1alpha1.BillingAccount, step string, err error) error {
	err = fmt.Errorf("%s: %w", step, err)
	if openmeter.IsTransient(err) {
		logger.Info("customer teardown transient failure; finalizer blocks deletion", "err", err.Error())
	} else {
		logger.Error(err, "customer teardown failure; finalizer blocks deletion")
	}
	f.event(account, "Warning", EventReasonDeleteFailed, err.Error())
	return err
}

func (f *customerLinkFinalizer) event(account *billingv1alpha1.BillingAccount, eventType, reason, msg string) {
	if f.Recorder != nil {
		f.Recorder.Event(account, eventType, reason, msg)
	}
}

// liveSubscriptionIDs returns the ids of subs still live: active, canceled
// (ending in the future) or scheduled (starting in the future). An
// immediately canceled subscription is inactive.
func liveSubscriptionIDs(subs []om.Subscription) []string {
	var live []string
	for _, s := range subs {
		switch s.Status {
		case om.SubscriptionStatusActive, om.SubscriptionStatusCanceled, om.SubscriptionStatusScheduled:
			live = append(live, s.Id)
		}
	}
	return live
}
