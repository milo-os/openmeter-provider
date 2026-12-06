#!/bin/bash
# The contract's first invoice is one invoice, sent as soon as its
# subscription starts, charging the fee from the contract's start to the
# first billing date after that: the fee's first period as OpenMeter
# prorates it from the subscription's start, and the catch-up for the days
# before, which together come to the fee charged from the contract's start.
# (The invoice writer, which doesn't run in e2e, folds them into one Stripe
# line; its unit tests cover that.) Nothing is left to invoice separately.
. ./lib.sh

id=$(customer_id)
from=$(live_subscription | jq -r '.activeFrom | sub("\\.[0-9]+Z$"; "Z")')
want=$(expected_first "$from")

check() {
  # The provider has invoiced the first charges: the entitlement records
  # it, or, with every fee caught up, no longer waits on the catch-up.
  record=$(kubectl get billingentitlement "$ENTITLEMENT" -n "$NS" -o jsonpath='{.metadata.annotations.openmeter\.miloapis\.com/contractCatchUp}')
  [ -z "$record" ] || [ "${record%;invoiced}" != "$record" ] || return 1
  invoices=$(om_get "/billing/invoices?customers=${id}&expand=lines" |
    jq -c '[.items[]? | select(.status != "gathering") | {id, status, total: .totals.total,
      lines: [.lines[]? | select(.deletedAt == null) | {name, total: .totals.total, from: .period.from, to: .period.to}]}]') || return 1
  contract=$(echo "$invoices" | jq -c '[.[] | select(any(.lines[]; .name == "Dedicated server"))]')
  [ "$(echo "$contract" | jq length)" = 1 ]
}
retry 40 check || fail "no single invoice with the contract's fee once its subscription started" "${invoices:-[]}"

got=$(echo "$contract" | jq -c '.[0] | [.lines[] | select(.name == "Dedicated server")]
  | {total: (map(.total | tonumber) | add * 100 | round / 100), from: (map(.from) | min), to: (map(.to) | max), lines: length}')
ok=$(jq -n --argjson got "$got" --argjson want "$want" '
  def t: sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601;
  $got.total == ($want.amount | tonumber) and ($got.from | t) == ($want.from | t) and ($got.to | t) == ($want.to | t) and $got.lines == 2')
[ "$ok" = "true" ] || fail "the first invoice should charge $(echo "$want" | jq -r .amount) for the fee from $(echo "$want" | jq -r .from) to $(echo "$want" | jq -r .to)" \
  "$(jq -nc --argjson got "$got" --argjson invoice "$(echo "$contract" | jq -c '.[0]')" '{got: $got, invoice: $invoice}')"

[ "$(events ContractCatchUpSeparate | jq length)" = 0 ] || fail "a catch-up was invoiced on its own" "$(events ContractCatchUpSeparate)"
echo "OK: one first invoice, $(echo "$got" | jq -r .total) for the fee from $(echo "$want" | jq -r .from) to $(echo "$want" | jq -r .to), as $(echo "$got" | jq -r .lines) lines"
