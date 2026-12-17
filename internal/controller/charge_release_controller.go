// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// chargeFinalizer is the finalizer this provider put on every billing
// Charge while it billed them.
const chargeFinalizer = "openmeter.billing.miloapis.com/charge"

var chargeGVK = schema.GroupVersionKind{Group: "billing.miloapis.com", Version: "v1alpha1", Kind: "Charge"}

// ChargeReleaseReconciler takes this provider's finalizer off billing's
// Charges. Billing is removing Charge: lines staff add go straight on the
// invoices it builds. Deleting the CRD deletes every Charge, and one that
// still had the finalizer would keep the CRD, and its namespace, from ever
// going.
//
// It reads only their metadata, so it doesn't need billing's Charge type.
// Remove it once no environment serves Charge.
type ChargeReleaseReconciler struct {
	client client.Client
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=charges,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=charges/finalizers,verbs=update

// Reconcile lets one Charge go.
func (r *ChargeReleaseReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	charge := chargeMetadata()
	if err := r.client.Get(ctx, req.NamespacedName, charge); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	base := charge.DeepCopy()
	if !controllerutil.RemoveFinalizer(charge, chargeFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.client.Patch(ctx, charge, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("released a charge", "charge", req.Name, "namespace", req.Namespace)
	return ctrl.Result{}, nil
}

func chargeMetadata() *metav1.PartialObjectMetadata {
	charge := &metav1.PartialObjectMetadata{}
	charge.SetGroupVersionKind(chargeGVK)
	return charge
}

// SetupWithManager wires the reconciler, only where billing still serves
// Charge: watching a kind that isn't served would stop the manager.
func (r *ChargeReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if _, err := mgr.GetRESTMapper().RESTMapping(chargeGVK.GroupKind(), chargeGVK.Version); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("look up %s: %w", chargeGVK, err)
	}
	r.client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("charge-release").
		For(chargeMetadata(), builder.OnlyMetadata, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return controllerutil.ContainsFinalizer(obj, chargeFinalizer)
		}))).
		Complete(r)
}
