// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// A Charge loses this provider's finalizer and nothing else, so it can be
// deleted with its CRD.
func TestChargeRelease(t *testing.T) {
	charge := &unstructured.Unstructured{}
	charge.SetGroupVersionKind(chargeGVK)
	charge.SetNamespace("org-a")
	charge.SetName("remote-hands")
	charge.SetFinalizers([]string{"example.com/other", chargeFinalizer})
	if err := unstructured.SetNestedField(charge.Object, "Remote hands", "spec", "description"); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(charge).Build()
	r := &ChargeReleaseReconciler{client: cl}
	key := types.NamespacedName{Namespace: "org-a", Name: "remote-hands"}
	for range 2 {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(chargeGVK)
	if err := cl.Get(context.Background(), client.ObjectKey(key), got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.GetFinalizers(), []string{"example.com/other"}) {
		t.Errorf("finalizers = %v, want only the other one", got.GetFinalizers())
	}
	if d, _, _ := unstructured.NestedString(got.Object, "spec", "description"); d != "Remote hands" {
		t.Errorf("spec = %v, want it untouched", got.Object["spec"])
	}

	// One that's gone already is fine.
	key.Name = "gone"
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Error(err)
	}
}
