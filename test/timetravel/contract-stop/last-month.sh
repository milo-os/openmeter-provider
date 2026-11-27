#!/bin/bash
# Moves the clock an hour into the contracts' last month (month 11) and
# checks that stop's and undo's subscriptions are canceled at the stop,
# with the stop recorded on their entitlements, and late's runs on.
set -euo pipefail
. ./lib.sh

start=$(contract_start)
month11=$(billing_date "$start" 11)
stop=$(billing_date "$start" 12)
clock to "$(plus_seconds "$month11" 5)"
resync_all
clock to "$(plus_seconds "$month11" 3600)"
resync_all
sync_and_invoice

canceled_at_stop() {
  use "$1"
  [ "$(annotation openmeter.miloapis.com/contractStopAt)" = "$stop" ] || return 1
  subscriptions | trim_time | jq -e --arg stop "$stop" '[.[] | select(.status == "canceled" and .activeTo == $stop)] | length == 1' >/dev/null
}
running_on() {
  use "$1"
  subscriptions | jq -e '[.[] | select(.status == "active" and .activeTo == null)] | length == 1' >/dev/null
}
for c in stop undo; do
  retry 20 canceled_at_stop "$c" || fail "${c}: the subscription was not canceled at the stop ${stop}" "$(subscriptions)"
done
retry 5 running_on late || fail "late: the subscription should run on" "$(subscriptions)"
echo "OK: stop and undo are canceled at ${stop}; late runs on"
