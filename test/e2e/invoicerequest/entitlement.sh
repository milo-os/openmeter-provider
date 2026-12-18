#!/bin/bash
# entitlement.sh entitles the account to the pay-as-you-go Offer.
set -euo pipefail
kubectl apply -n openmeter-system -f - <<YAML
apiVersion: billing.miloapis.com/v1alpha1
kind: BillingEntitlement
metadata:
  name: e2e-ir-entitlement
spec:
  billingAccountRef:
    name: e2e-ir-account
  offerRef:
    name: e2e-ir-payg
YAML
