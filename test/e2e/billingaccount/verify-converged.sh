#!/bin/sh
# verify-converged.sh <customer-key>
#
# Asserts the reconcile loop has actually SETTLED: samples the customer's
# updatedAt, waits long enough for several reconciles to run, and fails if it
# moved.
#
# This exists because a drift check shipped that could never converge,
# issuing a remote write on every single reconcile forever: the customer
# check compared a cleared contactInfo.email against a primaryEmail that a
# replace-PUT omitting the field never actually cleared. It was invisible to
# every other assertion here, because the end state still looked correct —
# only the endless rewriting was wrong. Anything that asserts "the desired
# value is present" cannot catch that; only watching for quiescence can.
set -eu

key="$1"
base="http://openmeter-api.openmeter-system.svc.cluster.local/api/v1"

fetch_updated_at() {
  # $1 = url. Prints the resource's updatedAt, or "" if unreadable.
  kubectl exec -n openmeter-system openmeter-query -- wget -q -O - "$1" 2>/dev/null \
    | sed -n 's/.*"updatedAt":"\([^"]*\)".*/\1/p'
}

customer_url="${base}/customers/${key}"

customer_before="$(fetch_updated_at "$customer_url")"
if [ -z "$customer_before" ]; then
  echo "could not read customer ${key} updatedAt; cannot assert convergence"
  exit 1
fi

# Long enough to span several reconciles. A non-converging drift check
# rewrites on every pass, and every watch event triggers one, so a loop shows
# up quickly — this doesn't need to be proportional to any requeue backoff.
sleep 12

customer_after="$(fetch_updated_at "$customer_url")"
if [ "$customer_before" != "$customer_after" ]; then
  echo "customer ${key} is still being rewritten: updatedAt moved ${customer_before} -> ${customer_after}"
  echo "the customer drift check never converges — EnsureCustomer is issuing an update on every reconcile"
  exit 1
fi

echo "converged: customer stopped changing (updatedAt stable at ${customer_before})"
