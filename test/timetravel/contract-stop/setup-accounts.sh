#!/bin/bash
# Creates the suite's three BillingAccounts, each with an Active card, as
# the contract suite does for its one (../../e2e/contract): neither billing's
# controllers nor stripe-provider run in e2e, so the payment method, its
# Stripe twin and billing's PaymentReady are fabricated.
set -euo pipefail
. ./lib.sh

customer=$(QUERY_POD="$QUERY_POD" sh ../../e2e/billingaccount/resolve-stripe-customer.sh "$NS" customerId)
method=$(QUERY_POD="$QUERY_POD" sh ../../e2e/billingaccount/resolve-stripe-customer.sh "$NS" paymentMethodId)

for c in $ACCOUNTS; do
  a=$(account_name "$c")
  kubectl apply -n "$NS" -f - >/dev/null <<YAML
apiVersion: billing.miloapis.com/v1alpha1
kind: BillingAccount
metadata:
  name: ${a}
spec:
  currencyCode: USD
  contactInfo:
    email: ${a}@example.com
---
apiVersion: billing.miloapis.com/v1alpha1
kind: PaymentMethod
metadata:
  name: ${a}-card
spec:
  billingAccountRef:
    name: ${a}
  displayName: E2E Contract Stop Card
---
apiVersion: stripe.billing.miloapis.com/v1alpha1
kind: StripePaymentMethod
metadata:
  name: ${a}-card
spec:
  paymentMethodRef:
    name: ${a}-card
YAML
  kubectl patch paymentmethod "${a}-card" -n "$NS" --subresource status --type merge \
    -p '{"status":{"phase":"Active"}}' >/dev/null
  kubectl patch stripepaymentmethod "${a}-card" -n "$NS" --subresource status --type merge \
    -p "{\"status\":{\"phase\":\"Active\",\"stripeCustomerId\":\"${customer}\",\"stripePaymentMethodId\":\"${method}\"}}" >/dev/null
  kubectl patch billingaccount "$a" -n "$NS" --type merge -p "{\"spec\":{\"defaultPaymentMethodRef\":{\"name\":\"${a}-card\"}}}" >/dev/null
  kubectl patch billingaccount "$a" -n "$NS" --subresource status --type merge -p '{"status":{"conditions":[
    {"type":"DefaultPaymentMethodReady","status":"True","reason":"PaymentMethodActive","message":"e2e","lastTransitionTime":"2024-01-01T00:00:00Z"},
    {"type":"PaymentReady","status":"True","reason":"PaymentMethodReady","message":"e2e","lastTransitionTime":"2024-01-01T00:00:00Z"}]}}' >/dev/null
done

for c in $ACCOUNTS; do
  a=$(account_name "$c")
  ok=""
  for _ in $(seq 1 20); do
    if kubectl get billingaccount "$a" -n "$NS" -o json | jq -e '.metadata.finalizers // [] | index("openmeter.miloapis.com/customer-link")' >/dev/null; then
      ok=1
      break
    fi
    sleep 3
  done
  [ -n "$ok" ] || fail "BillingAccount ${a} was not linked to an OpenMeter customer"
done
echo "OK: three accounts with an Active card"
