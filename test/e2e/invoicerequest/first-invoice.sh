#!/bin/bash
# When the contract starts, its setup fee and first month are invoiced
# straight away, with nobody asking. The contract started at midnight and
# the account moved onto it later in the day, so the provider started its
# subscription shortly after the move and caught up the hours before: the
# first month is two lines, OpenMeter's from the subscription's start and
# the catch-up from midnight, which come to the whole month's fee. They're
# on the one invoice with the setup fee. (The invoice writer, which doesn't
# run in e2e, folds them into one Stripe line.)
. ./lib.sh

id=$(customer_id)
today=$(date -u +%Y-%m-%d)

check() {
  invoices=$(om_get "/billing/invoices?customers=${id}&expand=lines" |
    jq -c '[.items[]? | select(.status != "gathering") | {id, status, total: .totals.total, lines: [.lines[]? | {name, total: .totals.total, from: .period.from}]}]') || return 1
  # Ending pay as you go can leave a draft for its last hours of usage,
  # often at zero; the contract's charges come on an invoice of their own.
  contract=$(echo "$invoices" | jq -c '[.[] | select(any(.lines[]; .name == "Server installation" or .name == "Dedicated server"))]')
  [ "$(echo "$contract" | jq -r --arg today "$today" 'length == 1 and (.[0].lines | map(.name) | unique) == ["Dedicated server", "Server installation"]
    and (.[0].lines | map(select(.name == "Server installation") | .total | tonumber) | add) == 1500
    and (.[0].lines | map(select(.name == "Dedicated server") | .total | tonumber) | add * 100 | round) == 100000
    and (.[0].lines | map(select(.name == "Dedicated server") | .from) | min)[0:10] == $today')" = "true" ]
}

if retry 45 check; then
  echo "OK: the setup fee and the whole first month, from midnight, invoiced straight away: $(echo "$contract" | jq -c '.[0]')"
  echo "    every invoice: $(echo "$invoices" | jq -c '[.[] | {status, total}]')"
  exit 0
fi
fail "the contract's first charges weren't invoiced together, the month from midnight" "${invoices:-[]}"
