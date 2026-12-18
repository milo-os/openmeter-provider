// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/finalizer"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	om "github.com/openmeterio/openmeter/api/client/go"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"

	"go.miloapis.com/openmeter-provider/internal/openmeter"
)

func baseBillingAccount() *billingv1alpha1.BillingAccount {
	return &billingv1alpha1.BillingAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "acme-account",
			Namespace: "org-a",
			UID:       types.UID("uid-1"),
		},
		Spec: billingv1alpha1.BillingAccountSpec{
			CurrencyCode: "USD",
		},
	}
}

// TestDesiredCustomerFromAccount_NamePrecedence guards
// BillingContactInfo.BusinessName's own documented convention: BusinessName
// wins if set, else ContactInfo.Name, else "namespace/name" as a fallback
// that's always non-empty (OpenMeter requires Name). The fallback includes
// the namespace — not just metadata.name — because BillingAccount is
// namespaced: two different orgs could each have an account literally named
// "acme-account", and bare metadata.name would make their OpenMeter
// customers indistinguishable by name.
func TestDesiredCustomerFromAccount_NamePrecedence(t *testing.T) {
	tests := []struct {
		name         string
		contactInfo  *billingv1alpha1.BillingContactInfo
		wantCustName string
	}{
		{
			name:         "no contactInfo falls back to namespace/name",
			contactInfo:  nil,
			wantCustName: "org-a/acme-account",
		},
		{
			name:         "contactInfo.name used over namespace/name",
			contactInfo:  &billingv1alpha1.BillingContactInfo{Email: "a@example.com", Name: "Jane Doe"},
			wantCustName: "Jane Doe",
		},
		{
			name:         "businessName wins over contactInfo.name",
			contactInfo:  &billingv1alpha1.BillingContactInfo{Email: "a@example.com", Name: "Jane Doe", BusinessName: "Acme Corp"},
			wantCustName: "Acme Corp",
		},
		{
			name:         "empty contactInfo.name/businessName falls back to namespace/name",
			contactInfo:  &billingv1alpha1.BillingContactInfo{Email: "a@example.com"},
			wantCustName: "org-a/acme-account",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := baseBillingAccount()
			account.Spec.ContactInfo = tt.contactInfo

			desired := desiredCustomerFromAccount(account, "uid-1")
			if desired.Name != tt.wantCustName {
				t.Errorf("Name = %q, want %q", desired.Name, tt.wantCustName)
			}
		})
	}
}

// TestDesiredCustomerFromAccount_NamespaceDisambiguatesIdenticalNames is the
// concrete scenario the namespace-qualified fallback exists for: two
// BillingAccounts in different namespaces sharing the exact same
// metadata.name must not collide on the OpenMeter customer's display Name
// (their Keys already differ via UID, but an operator searching OpenMeter's
// UI by name has no namespace to disambiguate with).
func TestDesiredCustomerFromAccount_NamespaceDisambiguatesIdenticalNames(t *testing.T) {
	orgA := baseBillingAccount()
	orgA.Namespace = "org-a"
	orgA.UID = types.UID("uid-a")

	orgB := baseBillingAccount()
	orgB.Namespace = "org-b"
	orgB.UID = types.UID("uid-b")

	nameA := desiredCustomerFromAccount(orgA, openmeter.CustomerKey(orgA.UID)).Name
	nameB := desiredCustomerFromAccount(orgB, openmeter.CustomerKey(orgB.UID)).Name
	if nameA == nameB {
		t.Errorf("identically-named accounts in different namespaces produced the same customer Name %q", nameA)
	}
}

// TestDesiredCustomerFromAccount_Address guards the
// BillingContactInfo.Address -> openmeter.Address mapping, including that
// no address is reported when contactInfo (or contactInfo.address) is unset.
func TestDesiredCustomerFromAccount_Address(t *testing.T) {
	t.Run("no contactInfo means no address", func(t *testing.T) {
		account := baseBillingAccount()
		desired := desiredCustomerFromAccount(account, "uid-1")
		if desired.Address != nil {
			t.Errorf("Address = %+v, want nil", desired.Address)
		}
	})

	t.Run("contactInfo without address means no address", func(t *testing.T) {
		account := baseBillingAccount()
		account.Spec.ContactInfo = &billingv1alpha1.BillingContactInfo{Email: "a@example.com"}
		desired := desiredCustomerFromAccount(account, "uid-1")
		if desired.Address != nil {
			t.Errorf("Address = %+v, want nil", desired.Address)
		}
	})

	t.Run("address fields map through, Region included", func(t *testing.T) {
		account := baseBillingAccount()
		account.Spec.ContactInfo = &billingv1alpha1.BillingContactInfo{
			Email: "a@example.com",
			Address: &billingv1alpha1.BillingAddress{
				Country:    "US",
				Line1:      "1 Infinite Loop",
				Line2:      "Suite 100",
				City:       "Cupertino",
				Region:     "CA",
				PostalCode: "95014",
			},
		}
		desired := desiredCustomerFromAccount(account, "uid-1")
		if desired.Address == nil {
			t.Fatal("Address is nil, want populated")
		}
		if desired.Address.Country != "US" ||
			desired.Address.Line1 != "1 Infinite Loop" ||
			desired.Address.Line2 != "Suite 100" ||
			desired.Address.City != "Cupertino" ||
			desired.Address.Region != "CA" ||
			desired.Address.PostalCode != "95014" {
			t.Errorf("Address = %+v, want full field-by-field match", desired.Address)
		}
	})
}

// TestTruncateCustomerName: OpenMeter caps customer names at 256
// characters; the namespace/name fallback can exceed that, which used to be
// a permanent 400 on every reconcile.
func TestTruncateCustomerName(t *testing.T) {
	short := "org-a/acme-account"
	if got := truncateCustomerName(short); got != short {
		t.Errorf("short name changed: %q", got)
	}

	exact := strings.Repeat("a", customerNameMaxLength)
	if got := truncateCustomerName(exact); got != exact {
		t.Error("a name of exactly the limit was changed")
	}

	long := strings.Repeat("n", 63) + "/" + strings.Repeat("x", 253)
	got := truncateCustomerName(long)
	if n := utf8.RuneCountInString(got); n != customerNameMaxLength {
		t.Errorf("truncated length = %d, want %d", n, customerNameMaxLength)
	}
	if got != truncateCustomerName(long) {
		t.Error("truncation is not deterministic")
	}
	if !strings.HasPrefix(got, strings.Repeat("n", 63)+"/") {
		t.Errorf("truncated name %q lost its prefix", got)
	}
	other := strings.Repeat("n", 63) + "/" + strings.Repeat("x", 252) + "y"
	if truncateCustomerName(other) == got {
		t.Error("two long names sharing a prefix truncated to the same name")
	}

	// Counted in runes, like OpenMeter's validator, not bytes.
	multibyte := strings.Repeat("é", 300)
	if n := utf8.RuneCountInString(truncateCustomerName(multibyte)); n != customerNameMaxLength {
		t.Errorf("multibyte truncated length = %d runes, want %d", n, customerNameMaxLength)
	}

	account := baseBillingAccount()
	account.Namespace = strings.Repeat("n", 63)
	account.Name = strings.Repeat("x", 253)
	if n := utf8.RuneCountInString(desiredCustomerFromAccount(account, "uid-1").Name); n > customerNameMaxLength {
		t.Errorf("desired name length = %d, want <= %d", n, customerNameMaxLength)
	}
}

// syncOpenMeterClient is an in-memory OpenMeter for the non-deleting
// Reconcile path.
type syncOpenMeterClient struct {
	openmeter.Client

	customers   map[openmeter.CustomerKey]om.Customer
	ensureCalls []openmeter.DesiredCustomer
	writes      int

	// ensureErr, when set, fails EnsureCustomer.
	ensureErr error
}

func newSyncOpenMeterClient() *syncOpenMeterClient {
	return &syncOpenMeterClient{customers: map[openmeter.CustomerKey]om.Customer{}}
}

func (f *syncOpenMeterClient) EnsureCustomer(_ context.Context, desired openmeter.DesiredCustomer) (om.Customer, error) {
	f.ensureCalls = append(f.ensureCalls, desired)
	if f.ensureErr != nil {
		return om.Customer{}, f.ensureErr
	}
	existing, ok := f.customers[desired.Key]
	email := desired.Email
	// Like the real client: subject keys are never set or changed.
	attribution := &om.CustomerUsageAttribution{SubjectKeys: []string{}}
	if ok && existing.UsageAttribution != nil {
		attribution = existing.UsageAttribution
	}
	want := om.Customer{
		Id:               "id-" + string(desired.Key),
		Name:             desired.Name,
		PrimaryEmail:     &email,
		UsageAttribution: attribution,
		UpdatedAt:        existing.UpdatedAt,
	}
	if ok && existing.Name == want.Name && derefString(existing.PrimaryEmail) == email {
		return existing, nil
	}
	f.writes++
	want.UpdatedAt = time.Date(2026, 1, 1, 0, 0, f.writes, 0, time.UTC)
	f.customers[desired.Key] = want
	return want, nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// syncHarness reconciles one live BillingAccount against syncOpenMeterClient.
type syncHarness struct {
	r        *BillingAccountReconciler
	k8s      client.Client
	omc      *syncOpenMeterClient
	recorder *record.FakeRecorder
	req      reconcile.Request
}

func newSyncHarness(t *testing.T, account *billingv1alpha1.BillingAccount, objs ...client.Object) *syncHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	// Already carrying the finalizer, so a pass goes straight to syncing.
	if len(account.Finalizers) == 0 {
		account.Finalizers = []string{CustomerLinkFinalizer}
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{account}, objs...)...).
		Build()
	omc := newSyncOpenMeterClient()
	recorder := record.NewFakeRecorder(100)
	r := &BillingAccountReconciler{Client: k8s, OpenMeterClient: omc, Recorder: recorder}
	r.Finalizers = finalizer.NewFinalizers()
	if err := r.Finalizers.Register(CustomerLinkFinalizer, &customerLinkFinalizer{OpenMeterClient: omc, Recorder: recorder}); err != nil {
		t.Fatalf("register: %v", err)
	}
	return &syncHarness{
		r: r, k8s: k8s, omc: omc, recorder: recorder,
		req: reconcile.Request{NamespacedName: types.NamespacedName{Namespace: account.Namespace, Name: account.Name}},
	}
}

func (h *syncHarness) reconcile(t *testing.T) reconcile.Result {
	t.Helper()
	res, err := h.r.Reconcile(context.Background(), h.req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (h *syncHarness) events() []string {
	var out []string
	for {
		select {
		case e := <-h.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// TestReconcile_SyncedOnlyWhenSomethingChanged: billing's own status writes
// re-run Reconcile constantly; Synced is emitted on the first sync and when
// the remote state changes, not on every pass.
func TestReconcile_SyncedOnlyWhenSomethingChanged(t *testing.T) {
	account := baseBillingAccount()
	account.Spec.ContactInfo = &billingv1alpha1.BillingContactInfo{Email: "a@example.com"}
	h := newSyncHarness(t, account)

	for range 3 {
		if res := h.reconcile(t); !res.IsZero() {
			t.Errorf("Result = %+v, want none", res)
		}
	}
	if n := countEvents(h.events(), EventReasonSynced); n != 1 {
		t.Errorf("%d Synced events across 3 passes with one change, want 1", n)
	}

	var current billingv1alpha1.BillingAccount
	if err := h.k8s.Get(context.Background(), h.req.NamespacedName, &current); err != nil {
		t.Fatalf("get: %v", err)
	}
	current.Spec.ContactInfo.Email = "b@example.com"
	if err := h.k8s.Update(context.Background(), &current); err != nil {
		t.Fatalf("update: %v", err)
	}
	h.reconcile(t)
	if n := countEvents(h.events(), EventReasonSynced); n != 1 {
		t.Errorf("%d Synced events after the customer changed, want 1", n)
	}
}

// TestReconcile_TakesOffTheBillingProfileFinalizer: the provider no longer
// keeps a billing profile per account, so the finalizer it put on for one is
// taken off, and the account's deletion isn't held up by it.
func TestReconcile_TakesOffTheBillingProfileFinalizer(t *testing.T) {
	account := baseBillingAccount()
	account.Finalizers = []string{CustomerLinkFinalizer, BillingProfileFinalizer}
	h := newSyncHarness(t, account)

	h.reconcile(t)
	var current billingv1alpha1.BillingAccount
	if err := h.k8s.Get(context.Background(), h.req.NamespacedName, &current); err != nil {
		t.Fatalf("get: %v", err)
	}
	if !slices.Equal(current.Finalizers, []string{CustomerLinkFinalizer}) {
		t.Errorf("finalizers = %v, want only %s", current.Finalizers, CustomerLinkFinalizer)
	}
	h.reconcile(t)
	if len(h.omc.ensureCalls) != 1 {
		t.Errorf("EnsureCustomer called %d times, want once, on the pass after", len(h.omc.ensureCalls))
	}
}

func activeBinding(account *billingv1alpha1.BillingAccount, project string) *billingv1alpha1.BillingAccountBinding {
	return &billingv1alpha1.BillingAccountBinding{
		ObjectMeta: metav1.ObjectMeta{Name: project, Namespace: account.Namespace},
		Spec: billingv1alpha1.BillingAccountBindingSpec{
			BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account.Name},
			ProjectRef:        billingv1alpha1.ProjectRef{Name: project},
		},
		Status: billingv1alpha1.BillingAccountBindingStatus{Phase: billingv1alpha1.BillingAccountBindingPhaseActive},
	}
}

// TestReconcile_ProjectBindingsDoNotTouchTheCustomer: usage is attributed by
// customer key (the submission consumer rewrites each event's subject to the
// account UID), so project bindings never reach the OpenMeter customer.
// Legacy keys stay as they are.
func TestReconcile_ProjectBindingsDoNotTouchTheCustomer(t *testing.T) {
	account := baseBillingAccount()
	h := newSyncHarness(t, account, activeBinding(account, "web"), activeBinding(account, "api"))
	email := ""
	h.omc.customers["uid-1"] = om.Customer{
		Id: "id-uid-1", Name: "org-a/acme-account", PrimaryEmail: &email,
		UsageAttribution: &om.CustomerUsageAttribution{SubjectKeys: []string{"projects/legacy"}},
	}

	h.reconcile(t)
	if h.omc.writes != 0 {
		t.Errorf("bindings caused %d customer write(s), want 0", h.omc.writes)
	}
	if got := h.omc.customers["uid-1"].UsageAttribution.SubjectKeys; !slices.Equal(got, []string{"projects/legacy"}) {
		t.Errorf("subject keys = %v, want the legacy keys untouched", got)
	}
}

func TestReconcile_OpenMeterFailuresAreReturned(t *testing.T) {
	transient := &openmeter.TransientError{Err: errors.New("unavailable"), StatusCode: 503}
	permanent := &openmeter.PermanentError{Err: errors.New("rejected"), StatusCode: 400}
	tests := []struct {
		name       string
		err        error
		wantReason string
	}{
		{name: "customer transient", err: transient, wantReason: syncReasonTransient},
		{name: "customer permanent", err: permanent, wantReason: syncReasonPermanent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSyncHarness(t, baseBillingAccount())
			h.omc.ensureErr = tt.err

			res, err := h.r.Reconcile(context.Background(), h.req)
			if !errors.Is(err, tt.err) {
				t.Fatalf("Reconcile error = %v, want it to wrap %v", err, tt.err)
			}
			if !res.IsZero() {
				t.Errorf("Result = %+v, want zero alongside an error", res)
			}
			events := h.events()
			if n := countEvents(events, EventReasonSyncFailed); n != 1 {
				t.Fatalf("%d SyncFailed events, want 1: %v", n, events)
			}
			if !strings.Contains(strings.Join(events, "\n"), tt.wantReason+":") {
				t.Errorf("events = %v, want the SyncFailed tagged %s", events, tt.wantReason)
			}
		})
	}
}

// TestReconcile_SyncFailedOnlyWhenTheFailureChanges: each retry of a
// persistent failure is logged and counted by controller-runtime, so the
// Warning event is emitted once, again when the failure changes, and again
// when it comes back after a successful sync, which reports Synced again.
func TestReconcile_SyncFailedOnlyWhenTheFailureChanges(t *testing.T) {
	h := newSyncHarness(t, baseBillingAccount())
	down := &openmeter.TransientError{Err: errors.New("unavailable"), StatusCode: 503}
	rejected := &openmeter.PermanentError{Err: errors.New("rejected"), StatusCode: 400}

	steps := []struct {
		name       string
		ensureErr  error
		wantFailed int
		wantSynced int
	}{
		{name: "first sync", wantSynced: 1},
		{name: "customer fails", ensureErr: down, wantFailed: 1},
		{name: "same failure retried", ensureErr: down},
		{name: "same failure retried again", ensureErr: down},
		{name: "fails differently", ensureErr: rejected, wantFailed: 1},
		{name: "recovered", wantSynced: 1},
		{name: "fails again", ensureErr: down, wantFailed: 1},
	}
	for _, step := range steps {
		h.omc.ensureErr = step.ensureErr
		_, err := h.r.Reconcile(context.Background(), h.req)
		if wantErr := step.ensureErr != nil; (err != nil) != wantErr {
			t.Fatalf("%s: Reconcile error = %v", step.name, err)
		}
		events := h.events()
		if n := countEvents(events, EventReasonSyncFailed); n != step.wantFailed {
			t.Errorf("%s: %d SyncFailed events, want %d: %v", step.name, n, step.wantFailed, events)
		}
		if n := countEvents(events, EventReasonSynced); n != step.wantSynced {
			t.Errorf("%s: %d Synced events, want %d: %v", step.name, n, step.wantSynced, events)
		}
	}
}
