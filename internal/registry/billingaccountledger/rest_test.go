// SPDX-License-Identifier: AGPL-3.0-only

package billingaccountledger

import (
	"context"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.miloapis.com/billing/api/usage/ledger"
	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

var now = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

// countingReader counts the reads a request makes of Milo.
type countingReader struct {
	client.Reader
	gets, lists int
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	return c.Reader.Get(ctx, key, obj, opts...)
}

func (c *countingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

func account(namespace, name string) *billingv1alpha1.BillingAccount {
	return &billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func invoice(namespace, account, name, total string) *billingv1alpha1.Invoice {
	issued := metav1.NewTime(now.AddDate(0, -1, 0))
	return &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       billingv1alpha1.InvoiceSpec{BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account}},
		Status: billingv1alpha1.InvoiceStatus{
			Phase: billingv1alpha1.InvoicePhaseOpen, CurrencyCode: "USD", Total: total, AmountDue: total, IssuedAt: &issued,
		},
	}
}

func newREST(t *testing.T, objs ...client.Object) (*REST, *countingReader) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	milo := &countingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
	r := NewREST(milo)
	r.now = func() time.Time { return now }
	return r, milo
}

// in is a request in namespace made in the organization, or on the
// platform when organization is "".
func in(namespace, organization string) context.Context {
	info := &user.DefaultInfo{Name: "alice@example.com"}
	if organization != "" {
		info.Extra = map[string][]string{
			usagev1alpha1.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"},
			usagev1alpha1.ParentTypeExtraKey:     {"Organization"},
			usagev1alpha1.ParentNameExtraKey:     {organization},
		}
	}
	return request.WithNamespace(request.WithUser(context.Background(), info), namespace)
}

// The ledger this server returns is billing's Build over the account's
// invoices and no one else's, read with one list however many there are.
func TestGet_IsBuildOverTheAccountsInvoices(t *testing.T) {
	objs := []client.Object{
		account("organization-acme", "main"), account("organization-acme", "second"), account("organization-other", "main"),
		invoice("organization-acme", "second", "second-1", "7.50"),
		invoice("organization-other", "main", "other-1", "999.00"),
	}
	var mine []billingv1alpha1.Invoice
	for i := range 40 {
		inv := invoice("organization-acme", "main", fmt.Sprintf("main-%02d", i), "10.00")
		objs = append(objs, inv)
		mine = append(mine, *inv)
	}
	r, milo := newREST(t, objs...)

	obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	got := obj.(*usagev1alpha1.BillingAccountLedger)
	want := ledger.Build(mine, now)
	if got.Status.Balance != "400.00" || got.Status.Balance != want.Balance || len(got.Status.Entries) != len(want.Entries) ||
		!got.Status.RetrievedAt.Time.Equal(now) {
		t.Errorf("status = balance %s with %d entries, want Build's %s with %d",
			got.Status.Balance, len(got.Status.Entries), want.Balance, len(want.Entries))
	}
	for _, e := range got.Status.Entries {
		if e.InvoiceRef.Name == "second-1" || e.InvoiceRef.Name == "other-1" {
			t.Errorf("the ledger holds another account's invoice %s", e.InvoiceRef.Name)
		}
	}
	if got.Name != "main" || got.Namespace != "organization-acme" {
		t.Errorf("object = %s/%s", got.Namespace, got.Name)
	}
	// The account, and one list of the namespace's invoices: never a read
	// per invoice.
	if milo.gets != 1 || milo.lists != 1 {
		t.Errorf("read Milo with %d gets and %d lists for 40 invoices, want 1 and 1", milo.gets, milo.lists)
	}
}

func TestGet_NotFoundAndEmpty(t *testing.T) {
	r, _ := newREST(t, account("organization-acme", "main"),
		// An invoice whose account is gone doesn't make a ledger.
		invoice("organization-acme", "gone", "gone-1", "5.00"))

	for _, name := range []string{"nope", "gone"} {
		if _, err := r.Get(in("organization-acme", "acme"), name, &metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("Get(%s) = %v, want NotFound", name, err)
		}
	}
	obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if s := obj.(*usagev1alpha1.BillingAccountLedger).Status; len(s.Entries) != 0 || s.Balance != "0" || s.Currency != "" {
		t.Errorf("status = %+v, want an empty ledger", s)
	}
}

func TestList_OneLedgerPerAccountInTheNamespace(t *testing.T) {
	r, milo := newREST(t,
		account("organization-acme", "main"), account("organization-acme", "second"), account("organization-acme", "new"),
		account("organization-other", "main"),
		invoice("organization-acme", "main", "main-1", "100.00"), invoice("organization-acme", "main", "main-2", "40.00"),
		invoice("organization-acme", "second", "second-1", "7.50"),
		invoice("organization-other", "main", "other-1", "999.00"),
	)
	obj, err := r.List(in("organization-acme", "acme"), &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	got := map[string]string{}
	for _, l := range obj.(*usagev1alpha1.BillingAccountLedgerList).Items {
		got[l.Name] = l.Status.Balance
	}
	if len(got) != 3 || got["main"] != "140.00" || got["second"] != "7.50" || got["new"] != "0" {
		t.Errorf("ledgers = %v, want main 140.00, second 7.50 and an empty new", got)
	}
	// The accounts and the invoices, once each.
	if milo.gets != 0 || milo.lists != 2 {
		t.Errorf("read Milo with %d gets and %d lists, want 0 and 2", milo.gets, milo.lists)
	}

	// kubectl get --field-selector metadata.name=second.
	obj, err = r.List(in("organization-acme", "acme"), &metainternalversion.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", "second"),
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if items := obj.(*usagev1alpha1.BillingAccountLedgerList).Items; len(items) != 1 || items[0].Name != "second" {
		t.Errorf("selected ledgers = %+v, want only second", items)
	}
}

func TestScope(t *testing.T) {
	objs := []client.Object{account("organization-acme", "main"), account("organization-other", "main")}
	project := request.WithNamespace(request.WithUser(context.Background(), &user.DefaultInfo{Extra: map[string][]string{
		usagev1alpha1.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"},
		usagev1alpha1.ParentTypeExtraKey:     {"Project"},
		usagev1alpha1.ParentNameExtraKey:     {"acme-web"},
	}}), "organization-acme")

	tests := []struct {
		name      string
		ctx       context.Context
		forbidden bool
	}{
		{"an organization reads its own namespace", in("organization-acme", "acme"), false},
		{"an organization can't read another's", in("organization-other", "acme"), true},
		{"staff read any namespace", in("organization-other", ""), false},
		{"a project can't read a ledger", project, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, milo := newREST(t, objs...)
			_, getErr := r.Get(tt.ctx, "main", &metav1.GetOptions{})
			_, listErr := r.List(tt.ctx, &metainternalversion.ListOptions{})
			if apierrors.IsForbidden(getErr) != tt.forbidden || apierrors.IsForbidden(listErr) != tt.forbidden {
				t.Errorf("Get = %v, List = %v, want forbidden %v", getErr, listErr, tt.forbidden)
			}
			if tt.forbidden && milo.gets+milo.lists != 0 {
				t.Errorf("a refused request read Milo %d times", milo.gets+milo.lists)
			}
		})
	}

	r, _ := newREST(t, objs...)
	if _, err := r.Get(request.WithNamespace(context.Background(), "organization-acme"), "main", &metav1.GetOptions{}); !apierrors.IsUnauthorized(err) {
		t.Errorf("Get without a user = %v, want Unauthorized", err)
	}
}
