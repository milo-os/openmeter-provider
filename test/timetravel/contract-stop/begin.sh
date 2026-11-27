#!/bin/bash
# Moves the clock to just after midnight tomorrow, starts the three
# contracts then, and waits for each to be subscribed. stop and undo are
# set to stop at the end of their 12-month term onto the pay-as-you-go
# Offer; late carries on month to month for now.
set -euo pipefail
. ./lib.sh

start=$(python3 -c '
from datetime import datetime, timedelta, timezone
d = datetime.now(timezone.utc).date() + timedelta(days=1)
print(f"{d.isoformat()}T00:00:00Z")')
clock to "$(plus_seconds "$start" 30)"

for c in $ACCOUNTS; do
  term='{"months": 12, "atEnd": "Stop", "offerAfterRef": {"name": "'"$PAYG"'"}}'
  [ "$c" = late ] && term='{"months": 12, "atEnd": "MonthToMonth"}'
  kubectl apply -n "$NS" -f - >/dev/null <<YAML
apiVersion: billing.miloapis.com/v1alpha1
kind: BillingEntitlement
metadata:
  name: $(entitlement_name "$c")
spec:
  billingAccountRef:
    name: $(account_name "$c")
  offerRef:
    name: ${OFFER}
  contract:
    startsAt: "${start}"
    term: ${term}
YAML
done

synced() {
  for c in $ACCOUNTS; do
    use "$c"
    [ -n "$(subscription_id)" ] || return 1
  done
}
retry 40 synced || fail "the contracts were not all subscribed"
echo "OK: three contracts started at ${start}"
