#!/bin/bash
# The contract's first invoice: the one-time fee and every fee billed in
# advance, each for its whole first period from the contract's start, and
# nothing billed in arrears.
#
# The provider starts the subscription at the contract's start when it gets
# to it within OpenMeter's tolerance. Here the contract started at midnight
# and the suite runs later in the day, so the provider starts the
# subscription shortly after the move and catches up the hours before: each
# fee billed in advance is two lines, OpenMeter's from the subscription's
# start and the catch-up from midnight, which come to the fee's full total
# (ContractCatchUpCharged). Once the subscription starts, the provider
# invoices them together. ../../timetravel starts one on time.
#
# On time, OpenMeter would invoice it after its collection interval, so the
# suite invoices the customer's pending lines itself, as the invoice suite
# does. Late, it leaves that to the provider, and waits for it.
set -euo pipefail
. ./lib.sh

want=$(expected e2e-ct-offer invoices 0 | jq -c '.[0]')
start=$(starts_at)
from=$(subscription | trim_time | jq -r '.active_from')
late=$(jq -n --arg start "$start" --arg from "$from" '($from | fromdateiso8601) - ($start | fromdateiso8601) > 120')

uid=$(kubectl get billingentitlement "$ENTITLEMENT" -n "$NS" -o jsonpath='{.metadata.uid}')
events() {
  kubectl get events -n "$NS" -o json --field-selector "involvedObject.uid=${uid},reason=$1" | jq '.items | length'
}
id=$(customer_id)
[ -n "$id" ] || fail "OpenMeter customer for ${ACCOUNT} not found"
if [ "$late" = true ]; then
  [ "$(events ContractCatchUpCharged)" -ge 1 ] || fail "the subscription started at ${from}, after the contract's start at ${start}, with no ContractCatchUpCharged event"
  echo "OK: the subscription started late, at ${from}, and the provider caught up the time from ${start}"
  # Recorded as invoiced, or gone once every fee is caught up: the fees
  # billed in arrears are caught up when OpenMeter works out their first
  # period, which needn't be yet.
  invoiced() {
    record=$(kubectl get billingentitlement "$ENTITLEMENT" -n "$NS" -o jsonpath='{.metadata.annotations.openmeter\.miloapis\.com/contractCatchUp}')
    [ -z "$record" ] || [ "${record%;invoiced}" != "$record" ]
  }
  retry 20 invoiced || fail "the provider didn't invoice the contract's first charges once its subscription started" "${record:-}"
else
  [ "$(events ContractCatchUpCharged)" = 0 ] || fail "ContractCatchUpCharged for a subscription that started on time, at ${from}"
  echo "OK: the subscription started at the contract's start"
  om POST "/billing/invoices/invoice" "{\"customerId\":\"${id}\"}" >/dev/null ||
    echo "invoicing pending lines: HTTP $(om_status) (the invoice may already exist)"
fi

check() {
  invoice=$(account_invoices | jq -c '.[0] // empty' | trim_time)
  [ -n "$invoice" ] || return 1
  # Each fee's lines, together: OpenMeter's and, late, its catch-up.
  got=$(echo "$invoice" | jq -c --argjson usage "$(usage_names e2e-ct-offer)" '[.lines[]? | select(.deletedAt == null and (.name | IN($usage[]) | not))]
    | group_by(.name) | map({name: .[0].name, total: (map(.totals.total | tonumber) | add), from: (map(.period.from) | min), to: (map(.period.to) | max)})')
  problems=$(jq -nc --argjson got "$got" --argjson want "$want" '
    [ ($want.lines | map(.name) | sort) as $wn | ($got | map(.name) | sort) as $gn
      | if $wn != $gn then "lines \($gn), want \($wn)" else empty end ]
    + [ $want.lines[] as $w | ($got | map(select(.name == $w.name)) | .[0] // empty) as $g
        | (if (($g.total - ($w.total | tonumber)) | fabs) > 0.001 then "\($w.name): \($g.total), want \($w.total)" else empty end),
          (if $w.from != $w.to and $g.from != $w.from then "\($w.name): period starts \($g.from), want \($w.from)" else empty end),
          (if $w.from != $w.to and $g.to != $w.to then "\($w.name): period ends \($g.to), want \($w.to)" else empty end) ]')
  [ "$problems" = "[]" ]
}

if retry 20 check; then
  echo "OK: the first invoice charges $(echo "$want" | jq -r '[.lines[].name] | join(", ")'), $(echo "$want" | jq -r .total) in all"
  [ "$(events ContractCatchUpSeparate)" = 0 ] || fail "a catch-up was invoiced on its own"
  exit 0
fi
fail "the first invoice is wrong: $(echo "${problems:-[\"no invoice\"]}" | jq -r 'join("; ")')" \
  "$(echo "${invoice:-{\}}" | jq -c '{id, status, total: .totals.total, lines: [.lines[]? | {name, type, total: .totals.total, period}]}')"
