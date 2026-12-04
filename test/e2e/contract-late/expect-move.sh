#!/bin/bash
# Moving the account onto a contract that started days ago ends pay as you
# go and starts the contract's subscription shortly after (the provider's
# late start), billing on the contract's day of the month. The entitlement
# records that the days before are still to be caught up, and the provider
# adds them while the subscription waits to start.
. ./lib.sh

payg=$(plan_key "$(kubectl get offer e2e-cl-payg -o jsonpath='{.metadata.uid}')")
contract=$(plan_key "$(kubectl get offer e2e-cl-offer -o jsonpath='{.metadata.uid}')")
customer=$(kubectl get billingaccount "$ACCOUNT" -n "$NS" -o jsonpath='{.metadata.uid}')

check() {
  all=$(om_get "/customers/${customer}/subscriptions" | jq -c '.items // []') || return 1
  sub=$(echo "$all" | jq -c '[.[] | select(.status != "inactive")] | if length == 1 then .[0] else empty end')
  [ -n "$sub" ] || return 1
  [ "$(echo "$sub" | jq -r --arg k "$contract" --arg d "$BILLING_DAY" \
    '.plan.key == $k and (.billingAnchor[8:10] | tonumber) == ($d | tonumber)')" = "true" ] || return 1
  [ "$(echo "$all" | jq -r --arg k "$payg" 'map(select(.plan.key == $k)) | length >= 1 and all(.status == "inactive")')" = "true" ]
}
retry 30 check || fail "the account isn't on one contract subscription billing on the ${BILLING_DAY}, with pay as you go ended" \
  "$(echo "${all:-[]}" | jq -c '[.[] | {id, status, plan: .plan.key, activeFrom, activeTo, billingAnchor}]')"

start=$(contract_start)
from=$(echo "$sub" | jq -r '.activeFrom')
[ "$(jq -n --arg s "$start" --arg f "$from" '($f | sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601) > ($s | fromdateiso8601)')" = "true" ] ||
  fail "the contract's subscription starts at ${from}, not after the contract's start, ${start}"
echo "OK: off pay as you go onto the contract, billing on the ${BILLING_DAY}, from ${from}"

caught() { [ "$(events ContractCatchUpCharged | jq length)" -ge 1 ]; }
retry 30 caught || fail "no ContractCatchUpCharged event" "$(events ContractCatchUpCharged)"
echo "OK: $(events ContractCatchUpCharged | jq -r '.[0]')"
