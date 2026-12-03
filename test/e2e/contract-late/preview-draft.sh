#!/bin/bash
# Before it's published, a preview of the draft contract charges its first
# invoice from its start, days ago, to the first billing date after now:
# what staff see in the portal's summary.
. ./lib.sh

kubectl apply -n "$NS" -f - <<YAML
apiVersion: billing.miloapis.com/v1alpha1
kind: InvoiceRequest
metadata:
  name: e2e-cl-preview-draft
spec:
  billingAccountRef:
    name: ${ACCOUNT}
  mode: Preview
  contractDraft:
    offerRef:
      name: e2e-cl-offer
    startsAt: "$(contract_start)"
    billingDay: DayOfMonth
    billingDayOfMonth: ${BILLING_DAY}
YAML

check() {
  st=$(kubectl get invoicerequest e2e-cl-preview-draft -n "$NS" -o json | jq -c '.status // {}')
  [ "$(echo "$st" | jq -r '.phase // ""')" = "Succeeded" ]
}
retry 30 check || fail "the draft preview didn't succeed" "${st:-{\}}"

want=$(expected_first "$(date -u +%Y-%m-%dT%H:%M:%SZ)")
ok=$(echo "$st" | jq -r --argjson want "$want" '
  (.lines | length) == 1
  and .lines[0].description == "Dedicated server"
  and (.lines[0].amount | tonumber) == ($want.amount | tonumber)
  and .lines[0].period.start[0:10] == $want.from[0:10]
  and ((.conditions[] | select(.type == "Completed") | .message) | contains("charged from " + $want.from[0:10]))')
[ "$ok" = "true" ] || fail "the draft preview should charge $(echo "$want" | jq -r .amount) from $(echo "$want" | jq -r .from)" "$st"
echo "OK: the draft previews $(echo "$st" | jq -r '.total') for $(echo "$st" | jq -c '.lines[0].period')"
