// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// EntitlementBillingAccountRefField indexes BillingEntitlements by the
// billing account they reference, so the BillingEntitlementReconciler can
// map account events to the entitlements they affect.
const EntitlementBillingAccountRefField = ".spec.billingAccountRef.name"

// AddIndexers installs the field indexers used by the openmeter-provider
// reconcilers. It accepts a FieldIndexer (rather than a Manager) so envtest
// setup can share the same wiring.
func AddIndexers(ctx context.Context, fi client.FieldIndexer) error {
	indexes := []struct {
		obj     client.Object
		field   string
		extract client.IndexerFunc
	}{
		{&billingv1alpha1.BillingEntitlement{}, EntitlementBillingAccountRefField, entitlementBillingAccountRef},
	}
	for _, idx := range indexes {
		if err := fi.IndexField(ctx, idx.obj, idx.field, idx.extract); err != nil {
			return err
		}
	}
	return nil
}

func entitlementBillingAccountRef(obj client.Object) []string {
	be, ok := obj.(*billingv1alpha1.BillingEntitlement)
	if !ok {
		return nil
	}
	return []string{be.Spec.BillingAccountRef.Name}
}
