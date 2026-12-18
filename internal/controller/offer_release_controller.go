// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// ProductPlanFinalizer is the finalizer the provider put on every GA Offer
// while it copied each into an OpenMeter plan.
const ProductPlanFinalizer = "openmeter.miloapis.com/product-plan"

// OfferReleaseReconciler takes this provider's finalizer off billing's
// Offers. OpenMeter no longer invoices, so Offers aren't copied into plans,
// and an Offer that still had the finalizer could never be deleted. The
// plans are left in OpenMeter: usage priced over the time an earlier
// subscription ran reads them.
type OfferReleaseReconciler struct {
	client client.Client
}

// +kubebuilder:rbac:groups=billing.miloapis.com,resources=offers,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=billing.miloapis.com,resources=offers/finalizers,verbs=update

// Reconcile lets one Offer go.
func (r *OfferReleaseReconciler) Reconcile(ctx context.Context, req reconcile.Request) (ctrl.Result, error) {
	var offer billingv1alpha1.Offer
	if err := r.client.Get(ctx, req.NamespacedName, &offer); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	base := offer.DeepCopy()
	if !controllerutil.RemoveFinalizer(&offer, ProductPlanFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.client.Patch(ctx, &offer, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("released an offer", "offer", req.Name)
	return ctrl.Result{}, nil
}

// SetupWithManager wires the reconciler.
func (r *OfferReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.client = mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).
		Named("offer-release").
		For(&billingv1alpha1.Offer{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			return controllerutil.ContainsFinalizer(obj, ProductPlanFinalizer)
		}))).
		Complete(r)
}
