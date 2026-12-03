#!/bin/bash
# Shared helpers for the contract-late suite.
set -euo pipefail
QUERY_POD=openmeter-query-cl
# shellcheck source=../offer/lib.sh
. ../offer/lib.sh

NS=openmeter-system
ACCOUNT=e2e-cl-account
ENTITLEMENT=e2e-cl-entitlement
# The contract's monthly fee, and the day of the month it bills on.
FEE=3100.00
BILLING_DAY=1
# How many days before today the contract starts.
DAYS_BACK=2

# customer_id — OpenMeter's internal id for the account's customer.
customer_id() {
  om_get "/customers/$(kubectl get billingaccount "$ACCOUNT" -n "$NS" -o jsonpath='{.metadata.uid}')" | jq -r '.id'
}

# contract_start — midnight UTC, DAYS_BACK days ago, in RFC 3339.
contract_start() {
  date -u -d "${DAYS_BACK} days ago" +%Y-%m-%dT00:00:00Z 2>/dev/null ||
    date -u -v-"${DAYS_BACK}"d +%Y-%m-%dT00:00:00Z
}

# live_subscription — the customer's one subscription that isn't over, as
# JSON: the contract's, scheduled to start shortly or active.
live_subscription() {
  om_get "/customers/$(kubectl get billingaccount "$ACCOUNT" -n "$NS" -o jsonpath='{.metadata.uid}')/subscriptions" |
    jq -c '[.items // [] | .[] | select(.status != "inactive")] | if length == 1 then .[0] else error("\(length) live subscriptions") end'
}

# events REASON — this entitlement's events with REASON, as a JSON array of
# messages. Its UID keeps out an earlier run's, which last an hour.
events() {
  local uid
  uid=$(kubectl get billingentitlement "$ENTITLEMENT" -n "$NS" -o jsonpath='{.metadata.uid}')
  kubectl get events -n "$NS" -o json --field-selector "involvedObject.uid=${uid},reason=$1" | jq -c '[.items[].message]'
}

# expected_first FROM — what the contract's first invoice charges for its
# fee when the account moved onto it at FROM (RFC 3339): see expected.py.
expected_first() {
  python3 expected.py "$FEE" "$BILLING_DAY" "$(contract_start)" "$1"
}
