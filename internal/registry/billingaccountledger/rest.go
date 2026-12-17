// SPDX-License-Identifier: AGPL-3.0-only

// Package billingaccountledger serves usage.billing.miloapis.com
// BillingAccountLedger: what changed a billing account's balance, in date
// order.
//
// A BillingAccountLedger is read-only and never stored. It's read with a
// GET or a LIST in the billing account's namespace (its organization's),
// named after the account, and worked out on each request by billing's
// ledger.Build, from the account's Invoices and from the balance Stripe
// holds for the customer, which stripe-provider reports on the account's
// StripeCustomer. The rules are billing's on purpose: this server only
// finds the invoices and the balance. Milo has already
// authenticated the caller and authorized billingaccountledgers.get or
// .list in the request's parent before the request gets here.
package billingaccountledger

import (
	"context"
	"fmt"
	"sort"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.miloapis.com/billing/api/usage/ledger"
	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

var resource = usagev1alpha1.Resource("billingaccountledgers")

// REST is the RESTStorage for BillingAccountLedger.
type REST struct {
	// milo reads BillingAccounts, Invoices and StripeCustomers from Milo.
	milo client.Reader
	// now is the time a ledger is worked out as of; time.Now when nil.
	now func() time.Time
}

var (
	_ rest.Storage              = &REST{}
	_ rest.Getter               = &REST{}
	_ rest.Lister               = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
	_ rest.TableConvertor       = &REST{}
)

// NewREST returns the RESTStorage for BillingAccountLedger. milo must be a
// cached reader that has BillingAccounts, Invoices and StripeCustomers: a
// request lists a namespace's invoices once, whatever their number, and
// that list must not be a call to Milo.
func NewREST(milo client.Reader) *REST {
	return &REST{milo: milo}
}

// New returns an empty BillingAccountLedger.
func (r *REST) New() runtime.Object {
	return &usagev1alpha1.BillingAccountLedger{}
}

// NewList returns an empty BillingAccountLedgerList.
func (r *REST) NewList() runtime.Object {
	return &usagev1alpha1.BillingAccountLedgerList{}
}

// Destroy cleans up resources on shutdown.
func (r *REST) Destroy() {}

// NamespaceScoped returns true: a ledger is read in its billing account's
// namespace.
func (r *REST) NamespaceScoped() bool {
	return true
}

// GetSingularName returns the singular resource name.
func (r *REST) GetSingularName() string {
	return "billingaccountledger"
}

// Get returns the ledger of the billing account called name in the
// request's namespace. It's NotFound when there's no such account, and an
// empty ledger for an account with no invoices.
func (r *REST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	namespace, err := requestNamespace(ctx)
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, apierrors.NewBadRequest("a BillingAccountLedger is read in its billing account's namespace")
	}

	var account billingv1alpha1.BillingAccount
	if err := r.milo.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &account); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, apierrors.NewNotFound(resource, name)
		}
		return nil, apierrors.NewInternalError(fmt.Errorf("reading billing account %s/%s: %w", namespace, name, err))
	}
	invoices, err := r.invoicesByAccount(ctx, namespace)
	if err != nil {
		return nil, err
	}
	customer, err := r.customer(ctx, &account)
	if err != nil {
		return nil, err
	}
	built := r.build(&account, invoices[name], customer)
	return &built, nil
}

// List returns the ledger of every billing account in the request's
// namespace, by name. It reads the namespace's billing accounts, its
// invoices and its Stripe customers once each, and groups the invoices by
// account.
func (r *REST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	namespace, err := requestNamespace(ctx)
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		// Every customer's ledger in one response is never what's wanted,
		// and staff tools read one organization at a time.
		return nil, apierrors.NewBadRequest("BillingAccountLedgers are listed in one namespace; name the organization's namespace")
	}

	var accounts billingv1alpha1.BillingAccountList
	if err := r.milo.List(ctx, &accounts, client.InNamespace(namespace)); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("listing billing accounts in %s: %w", namespace, err))
	}
	invoices, err := r.invoicesByAccount(ctx, namespace)
	if err != nil {
		return nil, err
	}

	customers, err := r.customersByName(ctx, namespace)
	if err != nil {
		return nil, err
	}

	list := &usagev1alpha1.BillingAccountLedgerList{Items: []usagev1alpha1.BillingAccountLedger{}}
	for i := range accounts.Items {
		account := &accounts.Items[i]
		// A ledger has no labels, and its only fields are its name and
		// namespace.
		if options != nil && options.FieldSelector != nil && !options.FieldSelector.Matches(ledgerFields(account)) {
			continue
		}
		if options != nil && options.LabelSelector != nil && !options.LabelSelector.Empty() {
			continue
		}
		list.Items = append(list.Items, r.build(account, invoices[account.Name], balanceOf(customers[account.Name], account)))
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	return list, nil
}

// invoicesByAccount lists the namespace's Invoices, once, and groups them
// by the billing account each belongs to. An account's ledger is built
// from its own group and nothing else. Invoices left over from before are
// left out: see leftover.
func (r *REST) invoicesByAccount(ctx context.Context, namespace string) (map[string][]billingv1alpha1.Invoice, error) {
	var invoices billingv1alpha1.InvoiceList
	if err := r.milo.List(ctx, &invoices, client.InNamespace(namespace)); err != nil {
		return nil, apierrors.NewInternalError(fmt.Errorf("listing invoices in %s: %w", namespace, err))
	}
	byAccount := map[string][]billingv1alpha1.Invoice{}
	for i := range invoices.Items {
		if leftover(&invoices.Items[i]) {
			continue
		}
		account := invoices.Items[i].Spec.BillingAccountRef.Name
		byAccount[account] = append(byAccount[account], invoices.Items[i])
	}
	return byAccount, nil
}

// build is the account's ledger from its invoices and its customer's
// balance.
func (r *REST) build(account *billingv1alpha1.BillingAccount, invoices []billingv1alpha1.Invoice, customer customerBalance) usagev1alpha1.BillingAccountLedger {
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	return usagev1alpha1.BillingAccountLedger{
		ObjectMeta: metav1.ObjectMeta{
			Name:      account.Name,
			Namespace: account.Namespace,
			// The account's, so the object has one: the ledger itself was
			// never created.
			CreationTimestamp: account.CreationTimestamp,
		},
		Status: ledger.Build(ledgerAccount(invoices, customer), now),
	}
}

func ledgerFields(account *billingv1alpha1.BillingAccount) fields.Set {
	return fields.Set{"metadata.name": account.Name, "metadata.namespace": account.Namespace}
}

// requestNamespace returns the namespace the request reads, after checking
// it against the parent the request was made in, which Milo forwards in
// the caller's user extras:
//
//   - On the platform (no parent, which Milo only authorizes for staff),
//     any namespace.
//   - In an organization, only that organization's namespace. A request
//     that names none is for it.
//   - Anywhere else, such as a project, nothing: a ledger shows a billing
//     account's invoices, which a project's members may not be allowed to
//     see.
//
// Milo authorizes billingaccountledgers.get or .list in the parent the
// request was made in. Which namespace that parent may read is checked
// here, as UsageQuery checks its scope, so reading another organization's
// ledger by naming its namespace never depends on anything upstream.
func requestNamespace(ctx context.Context) (string, error) {
	user, ok := request.UserFrom(ctx)
	if !ok || user == nil {
		return "", apierrors.NewUnauthorized("missing user in request context")
	}
	scope, err := usagev1alpha1.ScopeFromUserExtra(user.GetExtra())
	if err != nil {
		return "", apierrors.NewForbidden(resource, "", err)
	}
	namespace := request.NamespaceValue(ctx)
	switch scope.Type {
	case usagev1alpha1.UsageScopePlatform:
		return namespace, nil
	case usagev1alpha1.UsageScopeOrganization:
		own := usagev1alpha1.OrganizationNamespace(scope.Name)
		if namespace != "" && namespace != own {
			return "", apierrors.NewForbidden(resource, "",
				fmt.Errorf("namespace %q is not organization %q's", namespace, scope.Name))
		}
		return own, nil
	default:
		return "", apierrors.NewForbidden(resource, "",
			fmt.Errorf("a billing account's ledger cannot be read in a %s", scope.Type))
	}
}

// ConvertToTable prints ledgers for kubectl: the account, what it owes and
// how many entries are behind that.
func (r *REST) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	table := &metav1.Table{
		ColumnDefinitions: []metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name", Description: "The billing account."},
			{Name: "Balance", Type: "string", Description: "What the account owes now."},
			{Name: "Currency", Type: "string", Description: "The currency of the amounts."},
			{Name: "Entries", Type: "integer", Description: "How many entries the ledger holds."},
		},
	}
	row := func(l *usagev1alpha1.BillingAccountLedger) metav1.TableRow {
		return metav1.TableRow{
			Cells:  []any{l.Name, l.Status.Balance, l.Status.Currency, int64(len(l.Status.Entries))},
			Object: runtime.RawExtension{Object: l},
		}
	}
	switch obj := object.(type) {
	case *usagev1alpha1.BillingAccountLedger:
		table.Rows = append(table.Rows, row(obj))
	case *usagev1alpha1.BillingAccountLedgerList:
		for i := range obj.Items {
			table.Rows = append(table.Rows, row(&obj.Items[i]))
		}
	default:
		return nil, fmt.Errorf("not a BillingAccountLedger: %T", object)
	}
	return table, nil
}
