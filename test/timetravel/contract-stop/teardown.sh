#!/bin/bash
# Removes what setup-accounts.sh and begin.sh made, so the suite can run
# again: chainsaw only deletes what it applied itself. The accounts are let
# go although their invoices are still open (force-delete), as the contract
# suite does for its one.
. ./lib.sh

for c in $ACCOUNTS; do
  a=$(account_name "$c")
  kubectl annotate billingaccount "$a" -n "$NS" --overwrite \
    openmeter.miloapis.com/force-delete=true >/dev/null 2>&1 || true
  kubectl delete billingentitlement "$(entitlement_name "$c")" -n "$NS" --ignore-not-found --wait=false >/dev/null
done
for c in $ACCOUNTS; do
  a=$(account_name "$c")
  kubectl wait billingentitlement "$(entitlement_name "$c")" -n "$NS" --for=delete --timeout=120s >/dev/null 2>&1 || true
  kubectl delete stripepaymentmethod,paymentmethod "${a}-card" -n "$NS" --ignore-not-found --wait=false >/dev/null
  kubectl delete billingaccount "$a" -n "$NS" --ignore-not-found --wait=false >/dev/null
done
for c in $ACCOUNTS; do
  kubectl wait billingaccount "$(account_name "$c")" -n "$NS" --for=delete --timeout=120s >/dev/null 2>&1 ||
    echo "WARN: BillingAccount $(account_name "$c") is still being deleted" >&2
done

# A plan left live (a bridge plan, say) keeps the Offers' features from
# being archived, so the MeterDefinition can't go: list what is still there.
left=$(om3 GET "/plans?page%5Bsize%5D=100" 2>/dev/null |
  jq -c '[.data[]? | select(.deletedAt == null) | {key, version, status, effectiveFrom, effectiveTo}]' 2>/dev/null)
if [ -n "$left" ] && [ "$left" != "[]" ]; then
  echo "Plans OpenMeter still has: $left" >&2
fi
