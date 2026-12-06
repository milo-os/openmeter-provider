// SPDX-License-Identifier: AGPL-3.0-only

package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	basecompatibility "k8s.io/component-base/compatibility"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	usagev1alpha1 "go.miloapis.com/billing/api/usage/v1alpha1"
	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
	"go.miloapis.com/openmeter-provider/internal/openmeter"
	stripev1alpha1 "go.miloapis.com/stripe-provider/api/v1alpha1"
)

// fakeCache is a Milo cache backed by a fake client.
type fakeCache struct {
	client.Reader
	*informertest.FakeInformers
}

func (c fakeCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.Reader.Get(ctx, key, obj, opts...)
}

func (c fakeCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.Reader.List(ctx, list, opts...)
}

type fakeOpenMeter struct {
	openmeter.Client
}

func (fakeOpenMeter) GetCustomer(context.Context, openmeter.CustomerKey) (om.Customer, error) {
	return om.Customer{Id: "01ACME"}, nil
}

func (fakeOpenMeter) QueryMeter(_ context.Context, q openmeter.MeterQuery) ([]openmeter.MeterQueryRow, error) {
	return []openmeter.MeterQueryRow{{
		WindowStart: q.From,
		WindowEnd:   q.From.Add(24 * time.Hour),
		CustomerID:  "01ACME",
		GroupBy:     map[string]string{},
		Value:       18.2,
	}}, nil
}

// acmeParent is the user extras Milo forwards for a request made in
// organization acme.
var acmeParent = map[string][]string{
	usagev1alpha1.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"},
	usagev1alpha1.ParentTypeExtraKey:     {"Organization"},
	usagev1alpha1.ParentNameExtraKey:     {"acme"},
}

// newHandler builds the server without authentication or authorization
// (those are Milo's job, and the generic server skips them when unset) and
// returns its handler, which runs requests as a user in organization acme.
// objs are in Milo besides acme's billing account and a meter.
func newHandler(t *testing.T, objs ...client.Object) http.Handler {
	t.Helper()
	return newHandlerAs(t, acmeParent, objs...)
}

// newHandlerAs is newHandler for a user whose request carries extra.
func newHandlerAs(t *testing.T, extra map[string][]string, objs ...client.Object) http.Handler {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := stripev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	milo := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{
		&billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "organization-acme", Name: "acme-main", UID: types.UID("uid-1")}},
		&billingv1alpha1.MeterDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "cpu-hours"},
			Spec: billingv1alpha1.MeterDefinitionSpec{
				MeterName:   "compute.miloapis.com/cpu-hours",
				Phase:       billingv1alpha1.PhasePublished,
				Measurement: billingv1alpha1.MeterMeasurement{Aggregation: billingv1alpha1.MeterAggregationSum, Unit: "h"},
			},
		},
	}, objs...)...).Build()

	genericConfig := genericapiserver.NewRecommendedConfig(Codecs)
	genericConfig.EffectiveVersion = basecompatibility.NewEffectiveVersionFromString("1.35", "", "")
	genericConfig.ExternalAddress = "127.0.0.1:443"
	genericConfig.LoopbackClientConfig = &rest.Config{Host: "https://127.0.0.1:443"}
	ConfigureOpenAPI(genericConfig, "test")

	cfg := &Config{
		GenericConfig: genericConfig,
		ExtraConfig: ExtraConfig{
			MiloCache: fakeCache{Reader: milo, FakeInformers: &informertest.FakeInformers{}},
			OpenMeter: fakeOpenMeter{},
		},
	}
	server, err := cfg.Complete().New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// PrepareRun installs the OpenAPI endpoints.
	handler := server.GenericAPIServer.PrepareRun().Handler
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(request.WithUser(r.Context(), &user.DefaultInfo{Name: "alice@example.com", Extra: extra}))
		handler.ServeHTTP(w, r)
	})
}

func do(t *testing.T, h http.Handler, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out, _ := io.ReadAll(rec.Body)
	return rec.Code, out
}

func TestServer_CreateUsageQuery(t *testing.T) {
	h := newHandler(t)

	body := []byte(`{
		"apiVersion": "usage.billing.miloapis.com/v1alpha1",
		"kind": "UsageQuery",
		"metadata": {"name": "q"},
		"spec": {
			"startTime": "2026-10-05T00:00:00Z",
			"endTime": "2026-10-06T00:00:00Z",
			"granularity": "Day"
		}
	}`)
	code, out := do(t, h, http.MethodPost, "/apis/usage.billing.miloapis.com/v1alpha1/usagequeries", body)
	if code != http.StatusCreated {
		t.Fatalf("status = %d: %s", code, out)
	}

	var got usagev1alpha1.UsageQuery
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	if got.Kind != "UsageQuery" || got.APIVersion != "usage.billing.miloapis.com/v1alpha1" {
		t.Errorf("type = %s/%s", got.APIVersion, got.Kind)
	}
	if got.Spec.TimeZone != "UTC" {
		t.Errorf("defaults not applied: timeZone = %q", got.Spec.TimeZone)
	}
	if got.Status.Scope.Type != usagev1alpha1.UsageScopeOrganization || got.Status.Scope.Name != "acme" {
		t.Errorf("scope = %+v", got.Status.Scope)
	}
	if len(got.Status.Meters) != 1 || got.Status.Meters[0].Groupings[0].Series[0].Total != "18.2" {
		t.Errorf("meters = %+v", got.Status.Meters)
	}
}

func TestServer_InvalidQueryIs422(t *testing.T) {
	h := newHandler(t)
	body := []byte(`{"apiVersion": "usage.billing.miloapis.com/v1alpha1", "kind": "UsageQuery", "spec": {"startTime": "2026-10-05T00:00:00Z", "endTime": "2026-10-05T00:00:00Z"}}`)
	code, out := do(t, h, http.MethodPost, "/apis/usage.billing.miloapis.com/v1alpha1/usagequeries", body)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d: %s", code, out)
	}
}

func TestServer_OnlyCreateIsServed(t *testing.T) {
	h := newHandler(t)
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		path := "/apis/usage.billing.miloapis.com/v1alpha1/usagequeries"
		if method != http.MethodGet {
			path += "/q"
		}
		if code, _ := do(t, h, method, path, nil); code != http.StatusMethodNotAllowed && code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 405 or 404", method, path, code)
		}
	}
}

func TestServer_Discovery(t *testing.T) {
	h := newHandler(t)
	code, out := do(t, h, http.MethodGet, "/apis/usage.billing.miloapis.com/v1alpha1", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	var list metav1.APIResourceList
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.APIResources) != 2 {
		t.Fatalf("resources = %+v", list.APIResources)
	}
	byName := map[string]metav1.APIResource{}
	for _, r := range list.APIResources {
		byName[r.Name] = r
	}
	if r := byName["usagequeries"]; r.Kind != "UsageQuery" || r.Namespaced || strings.Join(r.Verbs, ",") != "create" {
		t.Errorf("resource = %+v, want cluster-scoped usagequeries with only create", r)
	}
	// Read-only: Milo's IAM has billingaccountledgers.get and .list and
	// nothing else.
	if r := byName["billingaccountledgers"]; r.Kind != "BillingAccountLedger" || !r.Namespaced ||
		r.SingularName != "billingaccountledger" || strings.Join(r.Verbs, ",") != "get,list" {
		t.Errorf("resource = %+v, want namespaced billingaccountledgers with only get and list", r)
	}
}

func TestServer_OpenAPI(t *testing.T) {
	h := newHandler(t)
	code, out := do(t, h, http.MethodGet, "/openapi/v3/apis/usage.billing.miloapis.com/v1alpha1", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	for _, want := range []string{"UsageQuerySpec", "BillingAccountLedgerStatus", "LedgerEntry",
		"/apis/usage.billing.miloapis.com/v1alpha1/namespaces/{namespace}/billingaccountledgers/{name}"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("OpenAPI v3 does not describe %s", want)
		}
	}
}

const ledgersPath = "/apis/usage.billing.miloapis.com/v1alpha1/namespaces/organization-acme/billingaccountledgers"

// ledgerInvoice is an issued invoice of account, with its total paid in
// full when paid is set.
func ledgerInvoice(namespace, account, name, total string, paid bool) *billingv1alpha1.Invoice {
	issued := metav1.NewTime(time.Date(2026, 11, 1, 1, 12, 0, 0, time.UTC))
	inv := &billingv1alpha1.Invoice{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       billingv1alpha1.InvoiceSpec{BillingAccountRef: billingv1alpha1.BillingAccountRef{Name: account}},
		Status: billingv1alpha1.InvoiceStatus{
			Phase: billingv1alpha1.InvoicePhaseOpen, CurrencyCode: "USD", Number: "ACME-" + name,
			Total: total, AmountPaid: "0.00", AmountDue: total, IssuedAt: &issued,
		},
	}
	if paid {
		at := metav1.NewTime(issued.Add(48 * time.Hour))
		inv.Status.Phase, inv.Status.AmountPaid, inv.Status.AmountDue, inv.Status.PaidAt = billingv1alpha1.InvoicePhasePaid, total, "0.00", &at
		inv.Status.Payments = []billingv1alpha1.InvoicePayment{{
			ID: "inpay_" + name, Status: billingv1alpha1.InvoicePaymentStatusSucceeded, Amount: total, Time: at,
			Method: &billingv1alpha1.InvoicePaymentMethod{Type: billingv1alpha1.InvoicePaymentMethodCard, Brand: "visa", Last4: "4242"},
		}}
	}
	return inv
}

// ledgerObjects are two accounts with invoices in organization acme, one
// without, and another organization's account with the same name as one of
// acme's.
func ledgerObjects() []client.Object {
	return []client.Object{
		&billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "organization-acme", Name: "acme-second"}},
		&billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "organization-acme", Name: "acme-new"}},
		&billingv1alpha1.BillingAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "organization-other", Name: "acme-main"}},
		ledgerInvoice("organization-acme", "acme-main", "main-1", "100.00", true),
		ledgerInvoice("organization-acme", "acme-main", "main-2", "40.00", false),
		ledgerInvoice("organization-acme", "acme-second", "second-1", "7.50", false),
		ledgerInvoice("organization-other", "acme-main", "other-1", "999.00", false),
	}
}

func TestServer_GetBillingAccountLedger(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	code, out := do(t, h, http.MethodGet, ledgersPath+"/acme-main", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	var got usagev1alpha1.BillingAccountLedger
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decoding the response: %v", err)
	}
	if got.Kind != "BillingAccountLedger" || got.APIVersion != "usage.billing.miloapis.com/v1alpha1" ||
		got.Name != "acme-main" || got.Namespace != "organization-acme" {
		t.Errorf("object = %s/%s %s/%s", got.APIVersion, got.Kind, got.Namespace, got.Name)
	}
	// Two invoices and the payment of one: what's left is the other. The
	// second account's invoice, and the other organization's account with
	// the same name, play no part.
	s := got.Status
	if s.Balance != "40.00" || s.Totals.Invoiced != "140.00" || s.Totals.Paid != "100.00" || s.Currency != "USD" || s.BalanceMismatch != "" {
		t.Errorf("status = %+v", s)
	}
	var entries []string
	for _, e := range s.Entries {
		entries = append(entries, string(e.Type)+" "+e.InvoiceRef.Name+" "+e.Amount)
	}
	want := []string{"Invoice main-1 100.00", "Invoice main-2 40.00", "Payment main-1 -100.00"}
	if strings.Join(entries, "; ") != strings.Join(want, "; ") {
		t.Errorf("entries = %v, want %v", entries, want)
	}
	if p := s.Entries[2].Payment; p == nil || p.MethodType != "Card" || p.Last4 != "4242" {
		t.Errorf("payment entry = %+v, want how it was paid", s.Entries[2].Payment)
	}
}

func TestServer_GetBillingAccountLedger_NotFound(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	code, out := do(t, h, http.MethodGet, ledgersPath+"/no-such-account", nil)
	if code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", code, out)
	}
	var status metav1.Status
	if err := json.Unmarshal(out, &status); err != nil || status.Reason != metav1.StatusReasonNotFound ||
		status.Details == nil || status.Details.Kind != "billingaccountledgers" {
		t.Errorf("status = %s, want NotFound for billingaccountledgers", out)
	}
}

func TestServer_GetBillingAccountLedger_NoInvoices(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	code, out := do(t, h, http.MethodGet, ledgersPath+"/acme-new", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	var got usagev1alpha1.BillingAccountLedger
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if s := got.Status; len(s.Entries) != 0 || s.Balance != "0" || s.OpeningBalance != "0" || s.Truncated || s.RetrievedAt.IsZero() {
		t.Errorf("status = %+v, want an empty ledger", s)
	}
}

func TestServer_ListBillingAccountLedgers(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	code, out := do(t, h, http.MethodGet, ledgersPath, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	var list usagev1alpha1.BillingAccountLedgerList
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatal(err)
	}
	if list.Kind != "BillingAccountLedgerList" {
		t.Errorf("kind = %q", list.Kind)
	}
	// One per billing account of the organization, by name, each from its
	// own invoices.
	var got []string
	for _, l := range list.Items {
		got = append(got, l.Name+"="+l.Status.Balance)
	}
	if want := "acme-main=40.00, acme-new=0, acme-second=7.50"; strings.Join(got, ", ") != want {
		t.Errorf("ledgers = %v, want %s", got, want)
	}
}

// Milo authorizes a request in the parent it was made in. Which namespace
// that parent may read is this server's to check.
func TestServer_BillingAccountLedgerScope(t *testing.T) {
	other := "/apis/usage.billing.miloapis.com/v1alpha1/namespaces/organization-other/billingaccountledgers"
	project := map[string][]string{
		usagev1alpha1.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"},
		usagev1alpha1.ParentTypeExtraKey:     {"Project"},
		usagev1alpha1.ParentNameExtraKey:     {"acme-web"},
	}
	tests := []struct {
		name  string
		extra map[string][]string
		path  string
		want  int
	}{
		{"an organization can't read another's ledger", acmeParent, other + "/acme-main", http.StatusForbidden},
		{"an organization can't list another's ledgers", acmeParent, other, http.StatusForbidden},
		{"a project can't read a ledger", project, ledgersPath + "/acme-main", http.StatusForbidden},
		{"staff read any organization's ledger", nil, other + "/acme-main", http.StatusOK},
		{"staff list one organization's ledgers", nil, other, http.StatusOK},
		{"nobody lists every organization's ledgers", nil, "/apis/usage.billing.miloapis.com/v1alpha1/billingaccountledgers", http.StatusBadRequest},
		{"an organization's list without a namespace is its own", acmeParent, "/apis/usage.billing.miloapis.com/v1alpha1/billingaccountledgers", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHandlerAs(t, tt.extra, ledgerObjects()...)
			code, out := do(t, h, http.MethodGet, tt.path, nil)
			if code != tt.want {
				t.Fatalf("status = %d, want %d: %s", code, tt.want, out)
			}
			if code == http.StatusOK && strings.Contains(tt.path, "organization-other/") && !strings.Contains(string(out), "999.00") {
				t.Errorf("the other organization's ledger = %s, want its 999.00 invoice", out)
			}
			if code == http.StatusOK && !strings.Contains(tt.path, "organization-other") && strings.Contains(string(out), "999.00") {
				t.Errorf("an organization's ledgers hold another organization's invoice: %s", out)
			}
		})
	}
}

func TestServer_BillingAccountLedgerIsReadOnly(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	body := []byte(`{"apiVersion":"usage.billing.miloapis.com/v1alpha1","kind":"BillingAccountLedger","metadata":{"name":"acme-main"}}`)
	for _, tt := range []struct{ method, path string }{
		{http.MethodPost, ledgersPath},
		{http.MethodPut, ledgersPath + "/acme-main"},
		{http.MethodDelete, ledgersPath + "/acme-main"},
		{http.MethodGet, ledgersPath + "?watch=true"},
	} {
		if code, out := do(t, h, tt.method, tt.path, body); code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405: %s", tt.method, tt.path, code, out)
		}
	}
}

// kubectl asks for a table.
func TestServer_BillingAccountLedgerTable(t *testing.T) {
	h := newHandler(t, ledgerObjects()...)
	req := httptest.NewRequest(http.MethodGet, ledgersPath, nil)
	req.Header.Set("Accept", "application/json;as=Table;v=v1;g=meta.k8s.io")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var table metav1.Table
	if err := json.Unmarshal(rec.Body.Bytes(), &table); err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 3 || len(table.ColumnDefinitions) != 4 || table.ColumnDefinitions[1].Name != "Balance" {
		t.Errorf("table = %d rows, columns %+v", len(table.Rows), table.ColumnDefinitions)
	}
}

// A served ledger with a credit note, a refund with and without one, a
// chargeback lost and one still open, and credit staff gave the customer,
// part of it applied to an invoice. Everything adds up to what Stripe says
// is still owed.
func TestServer_BillingAccountLedgerWithCreditsRefundsAndDisputes(t *testing.T) {
	const ns, acct = "organization-acme", "acme-main"
	at := func(day int) metav1.Time { return metav1.NewTime(time.Date(2026, 11, day, 9, 0, 0, 0, time.UTC)) }
	closed := at(20)

	credited := ledgerInvoice(ns, acct, "a-credited", "100.00", true)
	credited.Status.CreditNotes = []billingv1alpha1.InvoiceCreditNote{{
		ID: "cn_1", Number: "ACME-a-CN-01", Status: billingv1alpha1.InvoiceCreditNoteStatusIssued, Amount: "20.00",
		IssuedAt: at(10), Reason: billingv1alpha1.InvoiceCreditReasonRequestedByCustomer, Memo: "Two days of downtime",
	}}
	credited.Status.Refunds = []billingv1alpha1.InvoiceRefund{{
		ID: "re_1", Status: billingv1alpha1.InvoiceRefundStatusSucceeded, Amount: "20.00", Time: at(10),
		PaymentID: "inpay_a-credited", CreditNoteID: "cn_1",
	}}

	refunded := ledgerInvoice(ns, acct, "b-refunded", "50.00", true)
	refunded.Status.Refunds = []billingv1alpha1.InvoiceRefund{{
		ID: "re_2", Status: billingv1alpha1.InvoiceRefundStatusSucceeded, Amount: "10.00", Time: at(12),
		PaymentID: "inpay_b-refunded", Reason: billingv1alpha1.InvoiceCreditReasonDuplicate,
	}}

	lost := ledgerInvoice(ns, acct, "c-lost", "80.00", true)
	lost.Status.Disputes = []billingv1alpha1.InvoiceDispute{{
		ID: "dp_1", Status: billingv1alpha1.InvoiceDisputeStatusLost, Amount: "80.00", OpenedAt: at(14), ClosedAt: &closed,
		PaymentID: "inpay_c-lost", Reason: "fraudulent",
	}}

	disputed := ledgerInvoice(ns, acct, "d-disputed", "30.00", true)
	disputed.Status.Disputes = []billingv1alpha1.InvoiceDispute{{
		ID: "dp_2", Status: billingv1alpha1.InvoiceDisputeStatusOpen, Amount: "30.00", OpenedAt: at(16), PaymentID: "inpay_d-disputed",
	}}

	// Stripe took 15.00 of the customer's credit off this one.
	open := ledgerInvoice(ns, acct, "e-open", "60.00", false)
	open.Status.AmountDue = "45.00"
	open.Annotations = map[string]string{"openmeter.miloapis.com/stripeInvoiceId": "in_e"}

	isController := true
	customer := &stripev1alpha1.StripeCustomer{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: acct,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "billing.miloapis.com/v1alpha1", Kind: "BillingAccount", Name: acct, UID: "uid-1", Controller: &isController,
			}},
		},
		Status: stripev1alpha1.StripeCustomerStatus{
			StripeCustomerID: "cus_acme",
			Balance:          "-25.00",
			BalanceTransactions: []stripev1alpha1.StripeCustomerBalanceTransaction{
				{ID: "cbtxn_1", Type: "adjustment", Amount: "-40.00", Time: metav1.NewTime(time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)), Description: "Goodwill credit"},
				{ID: "cbtxn_2", Type: "applied_to_invoice", Amount: "15.00", Time: metav1.NewTime(time.Date(2026, 11, 1, 1, 12, 0, 0, time.UTC)), Invoice: "in_e"},
			},
		},
	}

	h := newHandler(t, credited, refunded, lost, disputed, open, customer)
	code, out := do(t, h, http.MethodGet, ledgersPath+"/"+acct, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, out)
	}
	var got usagev1alpha1.BillingAccountLedger
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decoding the response: %v", err)
	}

	var entries []string
	for _, e := range got.Status.Entries {
		ref := "-"
		if e.InvoiceRef != nil {
			ref = e.InvoiceRef.Name
		}
		entries = append(entries, string(e.Type)+" "+ref+" "+e.Amount)
	}
	want := []string{
		"BalanceAdjustment - -40.00",
		// Issued together on 1 November, by name.
		"Invoice a-credited 100.00", "Invoice b-refunded 50.00", "Invoice c-lost 80.00", "Invoice d-disputed 30.00", "Invoice e-open 60.00",
		// Paid two days later.
		"Payment a-credited -100.00", "Payment b-refunded -50.00", "Payment c-lost -80.00", "Payment d-disputed -30.00",
		// A credit note refunded to the customer: nothing owed either way.
		"CreditNote a-credited -20.00", "Refund a-credited 20.00",
		// A refund on its own: the ledger takes it off the invoice too.
		"Refund b-refunded 10.00", "RefundCredit b-refunded -10.00",
		// A chargeback puts the money back on what's owed until it's
		// decided; one that's lost is gone.
		"Dispute c-lost 80.00", "Dispute d-disputed 30.00", "DisputeLost c-lost -80.00",
	}
	if strings.Join(entries, "; ") != strings.Join(want, "; ") {
		t.Errorf("entries =\n%s\nwant\n%s", strings.Join(entries, "\n"), strings.Join(want, "\n"))
	}

	s := got.Status
	// 60.00 open less 40.00 credit, plus the 30.00 under an open chargeback.
	// That is the 45.00 still due on the open invoice, less the 25.00 of
	// credit left, plus the 30.00.
	if s.Balance != "50.00" || s.CustomerBalance != "-25.00" || s.BalanceMismatch != "" {
		t.Errorf("balance %s, customerBalance %s, mismatch %q; want 50.00, -25.00 and no mismatch", s.Balance, s.CustomerBalance, s.BalanceMismatch)
	}
	if tot := s.Totals; tot.Invoiced != "320.00" || tot.Paid != "260.00" || tot.CreditNotes != "30.00" || tot.Refunded != "30.00" ||
		tot.Disputed != "110.00" || tot.Voided != "80.00" || tot.Adjusted != "-40.00" {
		t.Errorf("totals = %+v", tot)
	}
	if s.Aging.Current != "45.00" || s.Aging.Overdue1To30 != "0.00" {
		t.Errorf("aging = %+v, want the open invoice's 45.00 as current", s.Aging)
	}

	bySource := map[string]usagev1alpha1.LedgerEntry{}
	for _, e := range s.Entries {
		if e.Source != nil {
			bySource[string(e.Type)+" "+e.Source.ID] = e
		}
	}
	if e := bySource["BalanceAdjustment cbtxn_1"]; e.InvoiceRef != nil || e.Source.Description != "Goodwill credit" {
		t.Errorf("adjustment = %+v (source %+v)", e, e.Source)
	}
	if e := bySource["CreditNote cn_1"]; e.Source.Number != "ACME-a-CN-01" || e.Source.Reason != "RequestedByCustomer" || e.Source.Description != "Two days of downtime" {
		t.Errorf("credit note source = %+v", e.Source)
	}
	if e := bySource["Refund re_2"]; e.Source.PaymentID != "inpay_b-refunded" || e.Source.Reason != "Duplicate" {
		t.Errorf("refund source = %+v", e.Source)
	}
	if e := bySource["DisputeLost dp_1"]; e.Source.Reason != "fraudulent" || !e.Time.Equal(&closed) {
		t.Errorf("lost dispute = %+v (source %+v)", e, e.Source)
	}
	if _, listed := bySource["BalanceAdjustment cbtxn_2"]; listed {
		t.Error("the credit applied to the invoice is an entry: the invoice's amountDue already counts it")
	}
}
