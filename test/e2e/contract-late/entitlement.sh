#!/bin/bash
# entitlement.sh payg|contract
#
# payg entitles the account to the pay-as-you-go Offer, with no contract.
# contract moves it onto the contract Offer, with a contract that started
# DAYS_BACK days ago and bills on BILLING_DAY: staff entering it late, as
# billing allows up to 31 days back (its webhook doesn't run in e2e).
. ./lib.sh
case "$1" in
  payg) contract="" ; offer=e2e-cl-payg ;;
  contract)
    offer=e2e-cl-offer
    contract="  contract:
    startsAt: \"$(contract_start)\"
    billingDay: DayOfMonth
    billingDayOfMonth: ${BILLING_DAY}" ;;
  *) echo "usage: entitlement.sh payg|contract" >&2; exit 2 ;;
esac
kubectl apply -n "$NS" -f - <<YAML
apiVersion: billing.miloapis.com/v1alpha1
kind: BillingEntitlement
metadata:
  name: ${ENTITLEMENT}
spec:
  billingAccountRef:
    name: ${ACCOUNT}
  offerRef:
    name: ${offer}
${contract}
YAML
