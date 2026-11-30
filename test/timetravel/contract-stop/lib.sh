#!/bin/bash
# The contract-stop suite's helpers: the contract suite's OpenMeter helpers
# (../../e2e/contract/lib.sh) and the time-travel clock (../contract/lib.sh),
# for three accounts sharing one clock:
#
#   stop  set to stop at the end of its 12-month term;
#   undo  set to stop, then changed back to month to month in its last month;
#   late  set to stop only after its term has ended, as if the provider had
#         missed the last month.
. ../contract/lib.sh

OFFER=e2e-cs-offer
PAYG=e2e-cs-payg
ACCOUNTS="stop undo late"

account_name() { echo "e2e-cs-$1"; }
entitlement_name() { echo "e2e-cs-$1"; }

# use CASE — point the shared helpers (customer_id, account_invoices, ...)
# at CASE's account and entitlement.
use() {
  ACCOUNT=$(account_name "$1")
  ENTITLEMENT=$(entitlement_name "$1")
}

# contract_start — the contracts' start, which all three share.
contract_start() {
  use stop
  starts_at
}

# plan_key OFFER — the OpenMeter plan key of OFFER: its UID, dashes as
# underscores.
plan_key() {
  kubectl get offer "$1" -o jsonpath='{.metadata.uid}' | tr '-' '_'
}

# subscriptions — the customer's subscriptions (v1 list), newest first.
subscriptions() {
  om GET "/customers/$(customer_key)/subscriptions?pageSize=100" | jq -c '.items // []'
}

# annotation NAME — the entitlement's annotation NAME, or empty.
annotation() {
  kubectl get billingentitlement "$ENTITLEMENT" -n "$NS" -o json | jq -r --arg k "$1" '.metadata.annotations[$k] // ""'
}

# resync_all — reconcile every entitlement now, as its requeue would.
resync_all() {
  for c in $ACCOUNTS; do
    kubectl annotate billingentitlement "$(entitlement_name "$c")" -n "$NS" --overwrite \
      "e2e.miloapis.com/resync=$(date +%s)-${RANDOM}" >/dev/null
  done
  sleep 10
}

# sync_and_invoice — run OpenMeter's subscription sync, as its CronJob
# would, then invoice every customer's pending lines.
sync_and_invoice() {
  local job="tt-cs-sync-$(date +%s)"
  kubectl create job -n "$NS" "$job" --from=cronjob/openmeter-subscription-sync >/dev/null
  kubectl wait -n "$NS" --for=condition=complete "job/${job}" --timeout=480s >/dev/null ||
    fail "subscription sync job ${job} did not complete" "$(kubectl logs -n "$NS" "job/${job}" --tail=20 2>&1)"
  kubectl delete job -n "$NS" "$job" --wait=false >/dev/null
  for c in $ACCOUNTS; do
    use "$c"
    local id=""
    for _ in $(seq 1 10); do
      id=$(customer_id 2>/dev/null) && [ -n "$id" ] && break
      sleep 3
    done
    [ -n "$id" ] || fail "no OpenMeter customer for ${ACCOUNT}"
    om POST "/billing/invoices/invoice" "{\"customerId\":\"${id}\"}" >/dev/null || true
  done
}

# fees_since TIME — the fixed-fee lines of the account's invoices created
# at or after TIME, as [{fee, name, total, from, to}] sorted by name. A
# line's name carries its quantity ("Remote hands: 4 hour × $50.00"); fee
# is the name without it. Usage lines are left out by their full name,
# which may itself hold a colon ("Network egress: GiB").
fees_since() {
  account_invoices | trim_time | jq -c --arg since "$1" --argjson usage "$(usage_names "$OFFER")" '
    [.[] | select(.createdAt >= $since) | .lines[]? | select(.deletedAt == null and (.name | IN($usage[]) | not))
      | {fee: (.name | sub(": .*$"; "")), name, total: .totals.total, from: .period.from, to: .period.to}] | sort_by(.name)'
}
