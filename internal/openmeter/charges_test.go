// SPDX-License-Identifier: AGPL-3.0-only

package openmeter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	om "github.com/openmeterio/openmeter/api/client/go"
)

// chargeServer is a fake OpenMeter holding one customer's invoices, for the
// charge calls: pending-line create, invoice list/get/replace and the
// invoice-now action.
type chargeServer struct {
	mu       sync.Mutex
	invoices map[string]*om.Invoice
	order    []string
	nextID   int

	created     []om.InvoicePendingLineCreateInput
	actions     []om.InvoicePendingLinesActionInput
	listQueries []string
}

func newChargeServer() *chargeServer {
	return &chargeServer{invoices: map[string]*om.Invoice{}}
}

func (s *chargeServer) id(prefix string) string {
	s.nextID++
	return prefix + strings.Repeat("0", 3) + string(rune('a'+s.nextID))
}

func (s *chargeServer) add(inv om.Invoice) {
	if inv.Customer.Id == nil {
		cust := "cust"
		inv.Customer.Id = &cust
	}
	s.invoices[inv.Id] = &inv
	s.order = append([]string{inv.Id}, s.order...)
}

func (s *chargeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/invoices/pending-lines"):
		var in om.InvoicePendingLineCreateInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.created = append(s.created, in)
		var gathering *om.Invoice
		for _, id := range s.order {
			if s.invoices[id].Status == om.InvoiceStatusGathering {
				gathering = s.invoices[id]
			}
		}
		if gathering == nil {
			s.add(om.Invoice{Id: s.id("gather"), Status: om.InvoiceStatusGathering, Lines: &[]om.InvoiceLine{}})
			gathering = s.invoices[s.order[0]]
		}
		var out []om.InvoiceLine
		for _, l := range in.Lines {
			line := om.InvoiceLine{Id: s.id("line"), Name: l.Name, InvoiceAt: l.InvoiceAt, Period: l.Period,
				Metadata: l.Metadata, RateCard: l.RateCard, ManagedBy: om.InvoiceLineManagedByManual}
			*gathering.Lines = append(*gathering.Lines, line)
			out = append(out, line)
		}
		gathering.UpdatedAt = gathering.UpdatedAt.Add(time.Second)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(om.InvoicePendingLineCreateResponse{Invoice: *gathering, Lines: out})

	case r.Method == http.MethodPost && path == "/api/v1/billing/invoices/invoice":
		var in om.InvoicePendingLinesActionInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.actions = append(s.actions, in)
		issued := om.Invoice{Id: s.id("inv"), Status: om.InvoiceStatusIssued, Lines: &[]om.InvoiceLine{}}
		for _, id := range s.order {
			inv := s.invoices[id]
			if inv.Status != om.InvoiceStatusGathering {
				continue
			}
			var keep []om.InvoiceLine
			for _, l := range *inv.Lines {
				if in.Filters != nil && in.Filters.LineIds != nil && contains(*in.Filters.LineIds, l.Id) {
					*issued.Lines = append(*issued.Lines, l)
				} else {
					keep = append(keep, l)
				}
			}
			inv.Lines = &keep
		}
		s.add(issued)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode([]om.Invoice{issued})

	case r.Method == http.MethodGet && path == "/api/v1/billing/invoices":
		s.listQueries = append(s.listQueries, r.URL.RawQuery)
		items := make([]om.Invoice, 0, len(s.order))
		for _, id := range s.order {
			items = append(items, *s.invoices[id])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(om.InvoicePaginatedResponse{Items: items, Page: 1, PageSize: len(items), TotalCount: len(items)})

	case strings.HasPrefix(path, "/api/v1/billing/invoices/"):
		id := strings.TrimPrefix(path, "/api/v1/billing/invoices/")
		inv, ok := s.invoices[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inv)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func newChargeTestClient(t *testing.T) (Client, *chargeServer) {
	t.Helper()
	s := newChargeServer()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

func testChargeLine() ChargeLine {
	return ChargeLine{
		Charge: "org-acme/install", ChargeUID: "uid-1", Currency: "USD", Name: "Cross-connect install",
		Amount: "450.00", Quantity: "2", UnitAmount: "250.00", DiscountPercent: "10",
		From: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC),
		InvoiceAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), TaxCode: "txcd_20030000",
	}
}

func TestCreateAndFindChargeLine(t *testing.T) {
	c, s := newChargeTestClient(t)
	ctx := context.Background()

	ref, err := c.CreateChargeLine(ctx, "cust", testChargeLine())
	if err != nil {
		t.Fatal(err)
	}
	if !ref.Pending() || ref.LineID == "" {
		t.Fatalf("ref = %+v", ref)
	}

	sent := s.created[0]
	line := sent.Lines[0]
	if sent.Currency != "USD" || line.Name != "Cross-connect install" {
		t.Errorf("sent %+v", sent)
	}
	if !line.Period.From.Equal(testChargeLine().From) || !line.Period.To.Equal(testChargeLine().To) {
		t.Errorf("period = %+v", line.Period)
	}
	flat, err := line.RateCard.Price.AsFlatPriceWithPaymentTerm()
	if err != nil || flat.Amount != "450.00" {
		t.Errorf("price = %+v, %v; want the amount after the discount", flat, err)
	}
	if line.RateCard.Discounts != nil {
		t.Error("a rate card discount was sent; OpenMeter drops it on manual lines")
	}
	if line.RateCard.TaxConfig == nil || line.RateCard.TaxConfig.Stripe.Code != "txcd_20030000" {
		t.Errorf("tax config = %+v", line.RateCard.TaxConfig)
	}
	md := *line.Metadata
	if md[ChargeUIDMetadataKey] != "uid-1" || md[ChargeQuantityMetadataKey] != "2" ||
		md[ChargeUnitMetadataKey] != "250.00" || md[ChargeDiscountMetadataKey] != "10" {
		t.Errorf("metadata = %v", md)
	}

	found, err := c.FindChargeLine(ctx, "cust", "uid-1")
	if err != nil || found == nil || found.LineID != ref.LineID {
		t.Fatalf("FindChargeLine = %+v, %v", found, err)
	}
	if !strings.Contains(s.listQueries[0], "expand=lines") {
		t.Errorf("list query %q doesn't expand lines", s.listQueries[0])
	}
	missing, err := c.FindChargeLine(ctx, "cust", "uid-other")
	if err != nil || missing != nil {
		t.Fatalf("FindChargeLine for another charge = %+v, %v", missing, err)
	}
}

func TestInvoiceChargeLinesNow(t *testing.T) {
	c, s := newChargeTestClient(t)
	ctx := context.Background()
	other := testChargeLine()
	other.ChargeUID = "uid-other"
	if _, err := c.CreateChargeLine(ctx, "cust", other); err != nil {
		t.Fatal(err)
	}
	ref, err := c.CreateChargeLine(ctx, "cust", testChargeLine())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.InvoiceChargeLinesNow(ctx, "cust", ref.LineID); err != nil {
		t.Fatal(err)
	}
	if got := s.actions[0].Filters; got == nil || got.LineIds == nil || len(*got.LineIds) != 1 || (*got.LineIds)[0] != ref.LineID {
		t.Fatalf("action filters = %+v; want only the one line", got)
	}
	found, err := c.FindChargeLine(ctx, "cust", "uid-1")
	if err != nil || found == nil || found.Pending() {
		t.Fatalf("after invoicing now: %+v, %v", found, err)
	}
	stillPending, _ := c.FindChargeLine(ctx, "cust", "uid-other")
	if stillPending == nil || !stillPending.Pending() {
		t.Fatalf("the other charge moved: %+v", stillPending)
	}
}

func TestInvoiceChargeLinesNow_Together(t *testing.T) {
	c, s := newChargeTestClient(t)
	ctx := context.Background()
	var ids []string
	for _, uid := range []string{"uid-gpu", "uid-cpu"} {
		line := testChargeLine()
		line.ChargeUID = uid
		ref, err := c.CreateChargeLine(ctx, "cust", line)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ref.LineID)
	}
	if err := c.InvoiceChargeLinesNow(ctx, "cust", ids...); err != nil {
		t.Fatal(err)
	}
	if len(s.actions) != 1 {
		t.Fatalf("actions = %d, want one for both lines", len(s.actions))
	}
	if got := s.actions[0].Filters; got == nil || got.LineIds == nil || !slices.Equal(*got.LineIds, ids) {
		t.Fatalf("action filters = %+v; want both lines", got)
	}
	gpu, _ := c.FindChargeLine(ctx, "cust", "uid-gpu")
	cpu, _ := c.FindChargeLine(ctx, "cust", "uid-cpu")
	if gpu == nil || cpu == nil || gpu.Pending() || gpu.InvoiceID != cpu.InvoiceID {
		t.Fatalf("lines = %+v and %+v, want both on one invoice", gpu, cpu)
	}
	if err := c.InvoiceChargeLinesNow(ctx, "cust"); !IsPermanent(err) {
		t.Errorf("no lines: err = %v, want permanent", err)
	}
}

// A catch-up line carries the fee's name and description, the amount after
// the fee's discount, and its amount before it in its metadata; it's found
// again by its UID. A subscription's fee lines are found on any invoice.
func TestCatchUpLines(t *testing.T) {
	c, s := newChargeTestClient(t)
	ctx := context.Background()
	from := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	started := time.Date(2026, time.December, 3, 18, 20, 31, 0, time.UTC)
	description := "ServicePricing metal-fee"

	ref, err := c.CreateCatchUpLine(ctx, "cust", CatchUpLine{
		UID: "be-uid/metal-fee", Pricing: "metal-fee", Currency: "USD", Name: "Metal", Description: &description,
		AmountBeforeDiscount: "200.00", DiscountPercent: 10, From: from, To: started, InvoiceAt: started,
	})
	if err != nil || ref.LineID == "" {
		t.Fatalf("CreateCatchUpLine = %+v, %v", ref, err)
	}
	line := s.created[0].Lines[0]
	flat, err := line.RateCard.Price.AsFlatPriceWithPaymentTerm()
	if err != nil || flat.Amount != "180.00" {
		t.Errorf("price = %+v, %v; want the amount after the discount", flat, err)
	}
	md := *line.Metadata
	if line.Name != "Metal" || line.Description == nil || *line.Description != description || !line.InvoiceAt.Equal(started) ||
		md[CatchUpMetadataKey] != "metal-fee" || md[CatchUpAmountMetadataKey] != "200.00" || md[ChargeDiscountMetadataKey] != "10" {
		t.Errorf("sent %+v, metadata %v", line, md)
	}
	if found, err := c.FindCatchUpLine(ctx, "cust", "be-uid/metal-fee"); err != nil || found == nil || found.LineID != ref.LineID {
		t.Errorf("FindCatchUpLine = %+v, %v", found, err)
	}
	if found, err := c.FindCatchUpLine(ctx, "cust", "be-uid/other-fee"); err != nil || found != nil {
		t.Errorf("FindCatchUpLine for another fee = %+v, %v", found, err)
	}

	var price om.RateCardUsageBasedPrice
	if err := price.FromFlatPriceWithPaymentTerm(om.FlatPriceWithPaymentTerm{Type: om.FlatPriceWithPaymentTermTypeFlat, Amount: "2723.81"}); err != nil {
		t.Fatal(err)
	}
	// OpenMeter returns the subscription's id as the item's.
	feeLine := func(id, sub string) om.InvoiceLine {
		return om.InvoiceLine{Id: id, Price: &price, Period: om.Period{From: from, To: started},
			Subscription: &om.InvoiceLineSubscriptionReference{Item: om.IDResource{Id: sub}, Subscription: om.IDResource{Id: "item-of-" + sub}}}
	}
	s.add(om.Invoice{Id: "inv-1", Status: om.InvoiceStatusIssued, Lines: &[]om.InvoiceLine{feeLine("fee-1", "sub-2"), feeLine("fee-0", "sub-1")}})
	lines, err := c.SubscriptionFeeLines(ctx, "cust", "sub-2")
	if err != nil || len(lines) != 1 || lines[0].Line.Id != "fee-1" || lines[0].Pending() {
		t.Fatalf("SubscriptionFeeLines = %+v, %v; want sub-2's line, already invoiced", lines, err)
	}
	if amount, err := FlatFeeLineAmount(lines[0].Line); err != nil || amount != "2723.81" {
		t.Errorf("FlatFeeLineAmount = %s, %v", amount, err)
	}
	other, err := c.OtherFeeLines(ctx, "cust", "sub-2", from, started)
	if err != nil || len(other) != 1 || other[0].Id != "fee-0" {
		t.Errorf("OtherFeeLines = %+v, %v; want sub-1's line alone", other, err)
	}
}
