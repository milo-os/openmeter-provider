#!/bin/bash
# Changes undo's term back to month to month after its cancel was scheduled,
# and checks the subscription carries on and the stop is forgotten.
set -euo pipefail
. ./lib.sh

use undo
kubectl patch billingentitlement "$ENTITLEMENT" -n "$NS" --type merge \
  -p '{"spec":{"contract":{"term":{"atEnd":"MonthToMonth","offerAfterRef":null}}}}' >/dev/null

continued() {
  [ -z "$(annotation openmeter.miloapis.com/contractStopAt)" ] || return 1
  subscriptions | jq -e '[.[] | select(.status == "active" and .activeTo == null)] | length == 1' >/dev/null
}
retry 20 continued || fail "undo: the subscription did not carry on" "$(subscriptions)"
echo "OK: undo's stop was undone and its subscription carries on"
