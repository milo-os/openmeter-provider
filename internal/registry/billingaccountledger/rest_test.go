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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"go.miloapis.com/billing/api/usage/ledger"
	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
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
	return &billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace, Name: name, UID: types.UID(namespace + "/" + name),
	}}
}

// stripeCustomer is the StripeCustomer stripe-provider keeps for account:
// named after it and controlled by it, with the customer's balance and the
// transactions behind it.
func stripeCustomer(account *billingv1alpha1.BillingAccount, balance string, transactions ...stripev1alpha1.StripeCustomerBalanceTransaction) *stripev1alpha1.StripeCustomer {
	isController := true
	return &stripev1alpha1.StripeCustomer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: account.Namespace, Name: account.Name,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: billingv1alpha1.GroupVersion.String(), Kind: "BillingAccount",
				Name: account.Name, UID: account.UID, Controller: &isController,
			}},
		},
		Spec: stripev1alpha1.StripeCustomerSpec{BillingAccountRef: stripev1alpha1.BillingAccountLocalRef{Name: account.Name}},
		Status: stripev1alpha1.StripeCustomerStatus{
			StripeCustomerID: "cus_" + account.Name, Balance: balance, BalanceTransactions: transactions,
		},
	}
}

func transaction(id, kind, amount string, at time.Time) stripev1alpha1.StripeCustomerBalanceTransaction {
	return stripev1alpha1.StripeCustomerBalanceTransaction{ID: id, Type: kind, Amount: amount, Time: metav1.NewTime(at)}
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
	if err := stripev1alpha1.AddToScheme(scheme); err != nil {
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
	want := ledger.Build(ledger.Account{Invoices: mine}, now)
	if got.Status.Balance != "400.00" || got.Status.Balance != want.Balance || len(got.Status.Entries) != len(want.Entries) ||
		!got.Status.RetrievedAt.Time.Equal(now) {
		t.Errorf("status = balance %s with %d entries, want Build's %s with %d",
			got.Status.Balance, len(got.Status.Entries), want.Balance, len(want.Entries))
	}
	for _, e := range got.Status.Entries {
		if e.InvoiceRef == nil || e.InvoiceRef.Name == "second-1" || e.InvoiceRef.Name == "other-1" {
			t.Errorf("the ledger holds another account's invoice %s", e.InvoiceRef.Name)
		}
	}
	if got.Name != "main" || got.Namespace != "organization-acme" {
		t.Errorf("object = %s/%s", got.Namespace, got.Name)
	}
	// The account, its Stripe customer, and one list of the namespace's
	// invoices: never a read per invoice.
	if milo.gets != 2 || milo.lists != 1 {
		t.Errorf("read Milo with %d gets and %d lists for 40 invoices, want 2 and 1", milo.gets, milo.lists)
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
	// The accounts, the invoices and the Stripe customers, once each.
	if milo.gets != 0 || milo.lists != 3 {
		t.Errorf("read Milo with %d gets and %d lists, want 0 and 3", milo.gets, milo.lists)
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

// Invoices nothing updates any more were never sent, so the account doesn't
// owe them.
func TestGet_LeavesOutLeftoverInvoices(t *testing.T) {
	annotated := func(name, annotation string) *billingv1alpha1.Invoice {
		inv := invoice("organization-acme", "main", name, "1000000.00")
		if annotation != "" {
			inv.Annotations = map[string]string{annotation: "x"}
		}
		return inv
	}
	for name, tt := range map[string]struct {
		inv  *billingv1alpha1.Invoice
		owed bool
	}{
		"amberflo-provider's":                 {annotated("main-2026-09", "amberflo.billing.miloapis.com/invoiceKey"), false},
		"one OpenMeter was still gathering":   {annotated("main-2026-10", "openmeter.miloapis.com/invoiceId"), false},
		"one OpenMeter issued":                {annotated("main-2026-10-1a1099475d", "openmeter.miloapis.com/invoiceId"), true},
		"a name that only looks like a month": {annotated("main-2-2026-10", "openmeter.miloapis.com/invoiceId"), true},
		"one billing built":                   {annotated("main-2026-10", ""), true},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newREST(t, account("organization-acme", "main"), tt.inv)
			obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got := len(obj.(*usagev1alpha1.BillingAccountLedger).Status.Entries) > 0; got != tt.owed {
				t.Errorf("in the ledger = %v, want %v", got, tt.owed)
			}
		})
	}
}

// Each of Stripe's balance transaction types is an Adjustment, an
// Overpayment, or left out because an invoice or a credit note already
// counts it. The types are every value of the Stripe client's
// CustomerBalanceTransactionType (github.com/stripe/stripe-go/v87 v87.1.0).
func TestBalanceChanges_EveryStripeType(t *testing.T) {
	const (
		adjustment  = string(ledger.BalanceChangeAdjustment)
		overpayment = string(ledger.BalanceChangeOverpayment)
		leftOut     = ""
	)
	stripeTypes := map[string]string{
		"adjustment":             adjustment,
		"initial":                adjustment,
		"migration":              adjustment,
		"invoice_overpaid":       overpayment,
		"applied_to_invoice":     leftOut,
		"unapplied_from_invoice": leftOut,
		"invoice_too_small":      leftOut,
		"invoice_too_large":      leftOut,
		"credit_note":            leftOut,
		// Types this provider doesn't expect to see. They move the balance,
		// so they're entries, not silence.
		"checkout_session_subscription_payment":          adjustment,
		"checkout_session_subscription_payment_canceled": adjustment,
		"unspent_receiver_credit":                        adjustment,
		// One Stripe adds later.
		"a_type_stripe_adds_later": adjustment,
	}
	for stripeType, want := range stripeTypes {
		t.Run(stripeType, func(t *testing.T) {
			tx := transaction("cbtxn_1", stripeType, "-12.50", now)
			tx.Description, tx.Invoice = "Why", "in_1"
			got := balanceChanges([]stripev1alpha1.StripeCustomerBalanceTransaction{tx}, map[string]string{"in_1": "main-2026-11"}, nil)
			if want == leftOut {
				if len(got) != 0 {
					t.Fatalf("changes = %+v, want none: an invoice or credit note already counts it", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("changes = %+v, want one", got)
			}
			c := got[0]
			// The amount keeps Stripe's sign, which is the ledger's.
			if string(c.Kind) != want || c.ID != "cbtxn_1" || c.Amount != "-12.50" || !c.Time.Equal(now) {
				t.Errorf("change = %+v, want a %s of -12.50", c, want)
			}
			// Only an overpayment names the invoice it came from.
			wantInvoice := ""
			if want == overpayment {
				wantInvoice = "main-2026-11"
			}
			if c.InvoiceName != wantInvoice {
				t.Errorf("invoice = %q, want %q", c.InvoiceName, wantInvoice)
			}
		})
	}
}

func TestBalanceChanges(t *testing.T) {
	got := balanceChanges([]stripev1alpha1.StripeCustomerBalanceTransaction{
		// A debit: the customer owes more.
		transaction("cbtxn_debit", "adjustment", "30.00", now),
		transaction("cbtxn_credit", "adjustment", "-40.00", now.Add(time.Hour)),
		// An overpayment of an invoice this account doesn't have.
		{ID: "cbtxn_over", Type: "invoice_overpaid", Amount: "-5.00", Time: metav1.NewTime(now), Invoice: "in_unknown"},
		// What can't be an entry is left out: no amount, no time.
		transaction("cbtxn_bad", "adjustment", "lots", now),
		{ID: "cbtxn_undated", Type: "adjustment", Amount: "-1.00"},
	}, map[string]string{"in_1": "main-2026-11"}, nil)
	if len(got) != 3 || got[0].Amount != "30.00" || got[1].Amount != "-40.00" ||
		got[2].Kind != ledger.BalanceChangeOverpayment || got[2].InvoiceName != "" {
		t.Errorf("changes = %+v", got)
	}
}

// The customer's balance with Stripe is part of the ledger: a credit staff
// gave is an entry, and credit Stripe applied to an invoice is why that
// invoice's amountDue is below its total. Without the balance, the ledger
// is out by what was applied.
func TestGet_CustomerBalance(t *testing.T) {
	main := account("organization-acme", "main")
	// A 60.00 invoice Stripe took 15.00 of the customer's credit off.
	inv := invoice("organization-acme", "main", "main-1", "60.00")
	inv.Status.AmountDue = "45.00"
	inv.Annotations = map[string]string{"openmeter.miloapis.com/stripeInvoiceId": "in_1"}
	credit := transaction("cbtxn_credit", "adjustment", "-40.00", now.AddDate(0, -2, 0))
	credit.Description = "Goodwill credit"
	applied := transaction("cbtxn_applied", "applied_to_invoice", "15.00", now.AddDate(0, -1, 0))
	applied.Invoice = "in_1"

	t.Run("reported", func(t *testing.T) {
		r, _ := newREST(t, main, inv, stripeCustomer(main, "-25.00", credit, applied))
		obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		s := obj.(*usagev1alpha1.BillingAccountLedger).Status
		// 60.00 invoiced less 40.00 credit is 20.00, which is the 45.00
		// still due less the 25.00 of credit left.
		if s.Balance != "20.00" || s.CustomerBalance != "-25.00" || s.BalanceMismatch != "" || s.Totals.Adjusted != "-40.00" {
			t.Errorf("balance %s, customerBalance %s, mismatch %q, adjusted %s", s.Balance, s.CustomerBalance, s.BalanceMismatch, s.Totals.Adjusted)
		}
		if len(s.Entries) != 2 || s.Entries[0].Type != usagev1alpha1.LedgerEntryBalanceAdjustment || s.Entries[0].Amount != "-40.00" ||
			s.Entries[0].InvoiceRef != nil || s.Entries[0].Source == nil || s.Entries[0].Source.Description != "" {
			t.Errorf("entries = %+v, want the credit without staff's note, then the invoice", s.Entries)
		}
	})

	t.Run("not reported", func(t *testing.T) {
		for name, objs := range map[string][]client.Object{
			"no StripeCustomer":                  {main, inv},
			"a StripeCustomer without a balance": {main, inv, stripeCustomer(main, "")},
			"a balance that isn't a number":      {main, inv, stripeCustomer(main, "unknown")},
		} {
			r, _ := newREST(t, objs...)
			obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
			if err != nil {
				t.Fatalf("%s: Get: %v", name, err)
			}
			// Nothing says where the 15.00 went, and the ledger says so.
			if s := obj.(*usagev1alpha1.BillingAccountLedger).Status; s.CustomerBalance != "" || s.Balance != "60.00" || s.BalanceMismatch != "15.00" {
				t.Errorf("%s: customerBalance %q, balance %s, mismatch %q", name, s.CustomerBalance, s.Balance, s.BalanceMismatch)
			}
		}
	})

	// Account credit an invoice used goes through the balance in Stripe, and
	// is the invoice's Credit entry and nothing else.
	t.Run("account credit", func(t *testing.T) {
		used := invoice("organization-acme", "main", "main-1", "60.00")
		used.Status.AmountDue, used.Status.CreditsApplied = "20.00", "40.00"
		given := transaction("cbtxn_given", "adjustment", "-45.00", now.AddDate(0, -1, 0))
		takenBack := transaction("cbtxn_back", "adjustment", "5.00", now.AddDate(0, -1, 0))
		given.AccountCredit, takenBack.AccountCredit = true, true
		r, _ := newREST(t, main, used, stripeCustomer(main, "0.00", given, transaction("cbtxn_used", "applied_to_invoice", "40.00", now.AddDate(0, -1, 0)), takenBack))
		obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if s := obj.(*usagev1alpha1.BillingAccountLedger).Status; s.Balance != "20.00" || s.BalanceMismatch != "" ||
			len(s.Entries) != 2 || s.Entries[1].Type != usagev1alpha1.LedgerEntryCredit || s.Entries[1].Amount != "-40.00" {
			t.Errorf("balance %s, mismatch %q, entries %+v; want the invoice and one credit of 40.00", s.Balance, s.BalanceMismatch, s.Entries)
		}
	})

	// A credit note credited to the balance is on its invoice, unless
	// OpenMeter made the invoice: then the change to the balance is all the
	// ledger has of it.
	t.Run("credit notes", func(t *testing.T) {
		paid := func(name string) *billingv1alpha1.Invoice {
			inv := invoice("organization-acme", "main", name, "60.00")
			inv.Status.Phase, inv.Status.AmountDue, inv.Status.AmountPaid = billingv1alpha1.InvoicePhasePaid, "0", "60.00"
			return inv
		}
		listed, unlisted := paid("main-1"), paid("main-2")
		listed.Status.CreditNotes = []billingv1alpha1.InvoiceCreditNote{{
			ID: "cn_listed", Status: billingv1alpha1.InvoiceCreditNoteStatusIssued, Amount: "10.00", IssuedAt: metav1.NewTime(now),
		}}
		onListed, onUnlisted := transaction("cbtxn_1", "credit_note", "-10.00", now), transaction("cbtxn_2", "credit_note", "-7.00", now)
		onListed.CreditNote, onUnlisted.CreditNote = "cn_listed", "cn_unlisted"
		r, _ := newREST(t, main, listed, unlisted, stripeCustomer(main, "-17.00", onListed, onUnlisted))
		obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		s := obj.(*usagev1alpha1.BillingAccountLedger).Status
		if s.Balance != "-17.00" || s.BalanceMismatch != "" || s.Totals.CreditNotes != "10.00" || s.Totals.Adjusted != "-7.00" {
			t.Errorf("balance %s, mismatch %q, totals %+v; want each credit note once", s.Balance, s.BalanceMismatch, s.Totals)
		}
	})

	// A StripeCustomer left by an earlier account of the same name says
	// nothing about this one.
	t.Run("another account's", func(t *testing.T) {
		earlier := main.DeepCopy()
		earlier.UID = "an-earlier-account"
		r, _ := newREST(t, main, inv, stripeCustomer(earlier, "-25.00", credit))
		obj, err := r.Get(in("organization-acme", "acme"), "main", &metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if s := obj.(*usagev1alpha1.BillingAccountLedger).Status; s.CustomerBalance != "" || len(s.Entries) != 1 {
			t.Errorf("status = %+v, want the invoice and no balance", s)
		}
	})

	// Each account of the namespace gets its own customer's balance.
	t.Run("list", func(t *testing.T) {
		second := account("organization-acme", "second")
		other := account("organization-other", "main")
		r, _ := newREST(t, main, second, other, inv,
			stripeCustomer(main, "-25.00", credit, applied),
			stripeCustomer(second, "0.00"),
			stripeCustomer(other, "-999.00", transaction("cbtxn_other", "adjustment", "-999.00", now)))
		obj, err := r.List(in("organization-acme", "acme"), &metainternalversion.ListOptions{})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		got := map[string]string{}
		for _, l := range obj.(*usagev1alpha1.BillingAccountLedgerList).Items {
			got[l.Name] = l.Status.CustomerBalance + " " + l.Status.Balance + " " + l.Status.BalanceMismatch
		}
		if len(got) != 2 || got["main"] != "-25.00 20.00 " || got["second"] != "0.00 0.00 " {
			t.Errorf("ledgers = %v", got)
		}
	})
}
