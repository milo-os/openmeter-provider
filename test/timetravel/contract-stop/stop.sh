#!/bin/bash
# Moves the clock to the stop, sets late to stop now (after its term has
# ended, as if the provider had missed the last month: billing's webhook,
# which would require stopsAt, doesn't run in e2e), invoices, and checks:
#
#   stop  moved onto pay-as-you-go from the stop, its last invoice has only
#         Remote hands for the month ending at the stop, and nothing in
#         advance for the month or year after;
#   undo  carries on: Rack space and a second year of Enterprise support in
#         advance, and Remote hands in arrears;
#   late  its contract subscription canceled late and reported, and moved
#         onto pay-as-you-go.
set -euo pipefail
. ./lib.sh

start=$(contract_start)
stop=$(billing_date "$start" 12)
clock to "$(plus_seconds "$stop" 5)"
resync_all
use late
kubectl patch billingentitlement "$ENTITLEMENT" -n "$NS" --type merge \
  -p '{"spec":{"contract":{"term":{"atEnd":"Stop","offerAfterRef":{"name":"'"$PAYG"'"}}}}}' >/dev/null
clock to "$(plus_seconds "$stop" 3600)"
resync_all
sync_and_invoice

payg=$(plan_key "$PAYG")
moved() {
  use "$1"
  [ "$(annotation openmeter.miloapis.com/contractStoppedAt)" = "$stop" ] || return 1
  subscriptions | trim_time | jq -e --arg plan "$payg" --arg stop "$2" '
    [.[] | select(.status == "active" and .plan.key == $plan and ($stop == "" or .activeFrom == $stop))] | length == 1' >/dev/null
}
retry 20 moved stop "$stop" || fail "stop: not moved onto ${PAYG} at ${stop}" "$(use stop; subscriptions)"
retry 20 moved late "" || fail "late: not moved onto ${PAYG}" "$(use late; subscriptions)"
kubectl get events -n "$NS" --field-selector "involvedObject.name=$(entitlement_name late),reason=ContractStoppedLate" -o json |
  jq -e '.items | length >= 1' >/dev/null || fail "late: no ContractStoppedLate event"

check_stop() {
  use stop
  got=$(fees_since "$stop")
  [ "$(echo "$got" | jq -c '[.[] | .name]')" = '["Remote hands"]' ] &&
    echo "$got" | jq -e --arg stop "$stop" '.[0].to == $stop' >/dev/null
}
retry 20 check_stop || fail "stop: its last invoice should have only Remote hands to ${stop}" "$(use stop; fees_since "$stop")"

check_undo() {
  use undo
  got=$(fees_since "$stop")
  [ "$(echo "$got" | jq -c '[.[] | .name] | unique')" = '["Enterprise support","Rack space","Remote hands"]' ]
}
retry 20 check_undo || fail "undo: should carry on billing every fee" "$(use undo; fees_since "$stop")"

echo "OK: stop ended at ${stop} with nothing charged after it; undo carries on; late was stopped late and reported"
