// SPDX-License-Identifier: AGPL-3.0-only

// Package stripe reads from Stripe what OpenMeter does not keep: the
// invoices in the Stripe account OpenMeter's Stripe app issues invoices in,
// both OpenMeter's and those staff create there by hand, with the links,
// numbers and amounts (credit notes, partial payments) Stripe has for them.
// It also writes the Milo invoice's name onto each one, so staff can find in
// Stripe an invoice they see in the portal.
package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultBaseURL is Stripe's API.
const DefaultBaseURL = "https://api.stripe.com"

// Stripe invoice statuses.
const (
	InvoiceStatusDraft         = "draft"
	InvoiceStatusOpen          = "open"
	InvoiceStatusPaid          = "paid"
	InvoiceStatusUncollectible = "uncollectible"
	InvoiceStatusVoid          = "void"
)

// MetadataOpenMeterInvoiceID is the metadata key OpenMeter's Stripe app sets
// to its own invoice id on every Stripe invoice it creates.
const MetadataOpenMeterInvoiceID = "om_invoice_id"

// maxInvoicePages bounds ListCustomerInvoices: 20 pages of 100 is far more
// invoices than one customer has.
const maxInvoicePages = 20

// Invoice is a Stripe invoice, with amounts in the currency's minor unit
// (cents for USD).
type Invoice struct {
	ID string
	// Number is the invoice number printed on the invoice, set once it is
	// finalized.
	Number   string
	Status   string
	Currency string // ISO 4217, upper case
	Total    int64
	// AmountDue is what the customer owes after credit notes issued before
	// payment, and AmountRemaining what's still to pay of it.
	AmountDue       int64
	AmountPaid      int64
	AmountRemaining int64
	Created         time.Time
	PeriodStart     time.Time
	PeriodEnd       time.Time
	DueDate         *time.Time
	PaidAt          *time.Time
	// FinalizedAt is when Stripe finalized the invoice, VoidedAt when it was
	// voided, and MarkedUncollectibleAt when it was written off; each is nil
	// until it happens.
	FinalizedAt           *time.Time
	VoidedAt              *time.Time
	MarkedUncollectibleAt *time.Time
	// TotalExcludingTax is Total less tax, nil when Stripe doesn't give it.
	// Discount is the sum of the invoice's discounts, on its lines and on
	// the invoice as a whole.
	TotalExcludingTax *int64
	Discount          int64
	// StartingBalance is the customer's balance Stripe carried onto the
	// invoice: positive for what they already owed, negative for credit.
	StartingBalance int64
	// HostedInvoiceURL is "" while the invoice is a draft.
	HostedInvoiceURL string
	Metadata         map[string]string
	// AttemptCount is how many times Stripe has tried to collect the
	// invoice, and NextPaymentAttempt when it will try next (nil when it
	// won't retry).
	AttemptCount       int64
	NextPaymentAttempt *time.Time
	// PaymentIntentID is the PaymentIntent collecting the invoice, on
	// Stripe API versions that still put it on the invoice. Later versions
	// list it under the invoice's payments; see LatestPaymentAttempt.
	PaymentIntentID string
}

// PaymentIntent statuses LatestPaymentAttempt reports.
const (
	PaymentIntentRequiresPaymentMethod = "requires_payment_method"
	PaymentIntentRequiresAction        = "requires_action"
	PaymentIntentProcessing            = "processing"
	PaymentIntentSucceeded             = "succeeded"
)

// PaymentAttempt is where the latest attempt to collect an invoice stands:
// its PaymentIntent's status and, when it failed, Stripe's error. The error
// is only for mapping onto a normalized reason; it must never be shown as
// is.
type PaymentAttempt struct {
	Status      string
	ErrorType   string
	ErrorCode   string
	DeclineCode string
}

// Invoices reads and annotates invoices in Stripe with the API key of the
// Stripe account OpenMeter's Stripe app issues invoices in.
type Invoices struct {
	apiKey     string
	baseURL    string
	httpClient *http.Client
}

// NewInvoices reads the Stripe API key from apiKeyFile and fails if the
// file is missing or empty.
func NewInvoices(apiKeyFile string) (*Invoices, error) {
	raw, err := os.ReadFile(apiKeyFile)
	if err != nil {
		return nil, fmt.Errorf("read Stripe API key: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return nil, fmt.Errorf("stripe API key file %s is empty", apiKeyFile)
	}
	return &Invoices{
		apiKey:     key,
		baseURL:    DefaultBaseURL,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// HostedInvoiceURL returns the URL of the Stripe-hosted page of the invoice
// with id invoiceID, where the customer can view it, download its PDF and
// pay it. It is "" while the invoice is a draft.
//
// Stripe expires the link 30 days after the invoice's due date, but a URL
// read through the API is guaranteed to work for at least 10 days, so
// callers must read it again before then.
func (c *Invoices) HostedInvoiceURL(ctx context.Context, invoiceID string) (string, error) {
	var invoice apiInvoice
	if err := c.do(ctx, http.MethodGet, "/v1/invoices/"+url.PathEscape(invoiceID), nil, &invoice); err != nil {
		return "", fmt.Errorf("get Stripe invoice %s: %w", invoiceID, err)
	}
	if invoice.HostedInvoiceURL == nil {
		return "", nil
	}
	return *invoice.HostedInvoiceURL, nil
}

// ListCustomerInvoices returns every invoice of the Stripe customer, drafts
// included, newest first.
func (c *Invoices) ListCustomerInvoices(ctx context.Context, customerID string) ([]Invoice, error) {
	var out []Invoice
	query := url.Values{"customer": {customerID}, "limit": {"100"}}
	for range maxInvoicePages {
		var page struct {
			Data    []apiInvoice `json:"data"`
			HasMore bool         `json:"has_more"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/invoices?"+query.Encode(), nil, &page); err != nil {
			return nil, fmt.Errorf("list Stripe invoices of customer %s: %w", customerID, err)
		}
		for _, inv := range page.Data {
			out = append(out, inv.invoice())
		}
		if !page.HasMore || len(page.Data) == 0 {
			return out, nil
		}
		query.Set("starting_after", page.Data[len(page.Data)-1].ID)
	}
	return nil, fmt.Errorf("list Stripe invoices of customer %s: more than %d pages", customerID, maxInvoicePages)
}

// LatestPaymentAttempt returns the state of the latest attempt to collect
// inv, or nil when Stripe has no PaymentIntent for it.
func (c *Invoices) LatestPaymentAttempt(ctx context.Context, inv Invoice) (*PaymentAttempt, error) {
	id := inv.PaymentIntentID
	if id == "" {
		var err error
		if id, err = c.latestInvoicePaymentIntent(ctx, inv.ID); err != nil {
			return nil, err
		}
	}
	if id == "" {
		return nil, nil
	}
	var pi struct {
		Status           string `json:"status"`
		LastPaymentError *struct {
			Type        string `json:"type"`
			Code        string `json:"code"`
			DeclineCode string `json:"decline_code"`
		} `json:"last_payment_error"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/payment_intents/"+url.PathEscape(id), nil, &pi); err != nil {
		return nil, fmt.Errorf("get Stripe PaymentIntent %s: %w", id, err)
	}
	attempt := &PaymentAttempt{Status: pi.Status}
	if e := pi.LastPaymentError; e != nil {
		attempt.ErrorType, attempt.ErrorCode, attempt.DeclineCode = e.Type, e.Code, e.DeclineCode
	}
	return attempt, nil
}

// latestInvoicePaymentIntent returns the PaymentIntent of the invoice's
// newest payment, from the invoice payments Stripe lists for it on API
// versions that no longer put payment_intent on the invoice.
func (c *Invoices) latestInvoicePaymentIntent(ctx context.Context, invoiceID string) (string, error) {
	var page struct {
		Data []struct {
			Created int64 `json:"created"`
			Payment struct {
				Type          string          `json:"type"`
				PaymentIntent json.RawMessage `json:"payment_intent"`
			} `json:"payment"`
		} `json:"data"`
	}
	query := url.Values{"invoice": {invoiceID}, "limit": {"100"}}
	if err := c.do(ctx, http.MethodGet, "/v1/invoice_payments?"+query.Encode(), nil, &page); err != nil {
		return "", fmt.Errorf("list payments of Stripe invoice %s: %w", invoiceID, err)
	}
	var id string
	var newest int64
	for _, p := range page.Data {
		if p.Payment.Type != "payment_intent" {
			continue
		}
		if pid := expandableID(p.Payment.PaymentIntent); pid != "" && (id == "" || p.Created > newest) {
			id, newest = pid, p.Created
		}
	}
	return id, nil
}

// expandableID returns the id of a Stripe field that is either an id or,
// when expanded, an object with one.
func expandableID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err == nil {
		return id
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}

// SetInvoiceMetadata sets the given metadata keys on the invoice, leaving
// its other keys as they are. Stripe allows this on an invoice in any
// status.
func (c *Invoices) SetInvoiceMetadata(ctx context.Context, invoiceID string, metadata map[string]string) error {
	form := url.Values{}
	for k, v := range metadata {
		form.Set("metadata["+k+"]", v)
	}
	if err := c.do(ctx, http.MethodPost, "/v1/invoices/"+url.PathEscape(invoiceID), form, nil); err != nil {
		return fmt.Errorf("set metadata on Stripe invoice %s: %w", invoiceID, err)
	}
	return nil
}

// do sends one request to Stripe and decodes the response into out, when
// out isn't nil. A POST sends form as its body.
func (c *Invoices) do(ctx context.Context, method, path string, form url.Values, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.apiKey, "")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, e.Error.Message)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// apiInvoice is the part of Stripe's invoice object this package reads.
type apiInvoice struct {
	ID                string            `json:"id"`
	Number            *string           `json:"number"`
	Status            *string           `json:"status"`
	Currency          string            `json:"currency"`
	Total             int64             `json:"total"`
	AmountDue         int64             `json:"amount_due"`
	AmountPaid        int64             `json:"amount_paid"`
	AmountRemaining   int64             `json:"amount_remaining"`
	Created           int64             `json:"created"`
	PeriodStart       int64             `json:"period_start"`
	PeriodEnd         int64             `json:"period_end"`
	DueDate           *int64            `json:"due_date"`
	HostedInvoiceURL  *string           `json:"hosted_invoice_url"`
	Metadata          map[string]string `json:"metadata"`
	StatusTransitions struct {
		PaidAt                *int64 `json:"paid_at"`
		FinalizedAt           *int64 `json:"finalized_at"`
		VoidedAt              *int64 `json:"voided_at"`
		MarkedUncollectibleAt *int64 `json:"marked_uncollectible_at"`
	} `json:"status_transitions"`
	TotalExcludingTax    *int64 `json:"total_excluding_tax"`
	TotalDiscountAmounts []struct {
		Amount int64 `json:"amount"`
	} `json:"total_discount_amounts"`
	StartingBalance    int64           `json:"starting_balance"`
	AttemptCount       int64           `json:"attempt_count"`
	NextPaymentAttempt *int64          `json:"next_payment_attempt"`
	PaymentIntent      json.RawMessage `json:"payment_intent"`
}

func (a apiInvoice) invoice() Invoice {
	var discount int64
	for _, d := range a.TotalDiscountAmounts {
		discount += d.Amount
	}
	return Invoice{
		ID:                    a.ID,
		Number:                deref(a.Number),
		Status:                deref(a.Status),
		Currency:              strings.ToUpper(a.Currency),
		Total:                 a.Total,
		AmountDue:             a.AmountDue,
		AmountPaid:            a.AmountPaid,
		AmountRemaining:       a.AmountRemaining,
		Created:               unix(a.Created),
		PeriodStart:           unix(a.PeriodStart),
		PeriodEnd:             unix(a.PeriodEnd),
		DueDate:               unixPtr(a.DueDate),
		PaidAt:                unixPtr(a.StatusTransitions.PaidAt),
		FinalizedAt:           unixPtr(a.StatusTransitions.FinalizedAt),
		VoidedAt:              unixPtr(a.StatusTransitions.VoidedAt),
		MarkedUncollectibleAt: unixPtr(a.StatusTransitions.MarkedUncollectibleAt),
		TotalExcludingTax:     a.TotalExcludingTax,
		Discount:              discount,
		StartingBalance:       a.StartingBalance,
		HostedInvoiceURL:      deref(a.HostedInvoiceURL),
		Metadata:              a.Metadata,
		AttemptCount:          a.AttemptCount,
		NextPaymentAttempt:    unixPtr(a.NextPaymentAttempt),
		PaymentIntentID:       expandableID(a.PaymentIntent),
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func unix(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

func unixPtr(sec *int64) *time.Time {
	if sec == nil || *sec == 0 {
		return nil
	}
	t := unix(*sec)
	return &t
}

// zeroDecimalCurrencies are the currencies Stripe counts in whole units
// rather than hundredths (https://docs.stripe.com/currencies#zero-decimal).
var zeroDecimalCurrencies = map[string]bool{
	"BIF": true, "CLP": true, "DJF": true, "GNF": true, "JPY": true, "KMF": true,
	"KRW": true, "MGA": true, "PYG": true, "RWF": true, "UGX": true, "VND": true,
	"VUV": true, "XAF": true, "XOF": true, "XPF": true,
}

// FormatAmount writes an amount in currency's minor unit as a decimal
// string, the way Milo Invoices carry amounts: 123456 USD is "1234.56".
func FormatAmount(minor int64, currency string) string {
	if zeroDecimalCurrencies[strings.ToUpper(currency)] {
		return fmt.Sprintf("%d", minor)
	}
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
}
