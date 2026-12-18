// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	billingv1alpha1 "go.miloapis.com/billing/api/v1alpha1"
)

// TestOfferRelease takes this provider's finalizer off an Offer, deleting or
// not, and leaves the others.
func TestOfferRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := billingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	offers := []*billingv1alpha1.Offer{
		{ObjectMeta: metav1.ObjectMeta{Name: "live", Finalizers: []string{ProductPlanFinalizer, "billing.miloapis.com/other"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "deleting", Finalizers: []string{ProductPlanFinalizer, "billing.miloapis.com/other"}, DeletionTimestamp: &now}},
	}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(offers[0], offers[1]).Build()
	r := &OfferReleaseReconciler{client: k8s}
	for _, o := range offers {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: o.Name}}); err != nil {
			t.Fatalf("%s: Reconcile: %v", o.Name, err)
		}
		var got billingv1alpha1.Offer
		if err := k8s.Get(context.Background(), types.NamespacedName{Name: o.Name}, &got); err != nil {
			t.Fatalf("%s: get: %v", o.Name, err)
		}
		if !slices.Equal(got.Finalizers, []string{"billing.miloapis.com/other"}) {
			t.Errorf("%s: finalizers = %v, want only billing's", o.Name, got.Finalizers)
		}
	}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "gone"}}); err != nil {
		t.Errorf("missing offer: %v", err)
	}
}
