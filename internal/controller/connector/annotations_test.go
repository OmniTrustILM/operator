/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"maps"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
)

const testAccountKey = "example.com/role"

func TestMergeAnnotations(t *testing.T) {
	tests := map[string]struct {
		live, desired, want map[string]string
	}{
		"nothing wanted, nothing recorded": {
			live: map[string]string{testForeignKey: "x"},
			want: map[string]string{testForeignKey: "x"},
		},
		"no annotations at all": {},
		"first pass only records": {
			live:    map[string]string{"old": "1", testForeignKey: "x"},
			desired: map[string]string{"b": "2", "a": "1"},
			want: map[string]string{
				"old": "1", testForeignKey: "x", "a": "1", "b": "2", appliedAnnotation: "a,b",
			},
		},
		"a recorded key that is no longer wanted goes": {
			live:    map[string]string{"a": "1", "b": "2", testForeignKey: "x", appliedAnnotation: "a,b"},
			desired: map[string]string{"a": "3"},
			want:    map[string]string{"a": "3", testForeignKey: "x", appliedAnnotation: "a"},
		},
		"the record goes with the last key": {
			live: map[string]string{"a": "1", testForeignKey: "x", appliedAnnotation: "a"},
			want: map[string]string{testForeignKey: "x"},
		},
		"a configured record does not replace the operator's": {
			live:    map[string]string{"a": "1", testForeignKey: "x", appliedAnnotation: "a"},
			desired: map[string]string{"b": "2", appliedAnnotation: testForeignKey},
			want:    map[string]string{"b": "2", testForeignKey: "x", appliedAnnotation: "b"},
		},
		"a configured record alone leaves none": {
			desired: map[string]string{appliedAnnotation: testForeignKey},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			live := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: maps.Clone(tc.live)}}
			desired := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Annotations: maps.Clone(tc.desired)}}
			for pass := range 2 {
				mergeAnnotations(live, desired)
				if !maps.Equal(live.Annotations, tc.want) {
					t.Fatalf("pass %d: got %v, want %v", pass+1, live.Annotations, tc.want)
				}
			}
			if !maps.Equal(desired.Annotations, tc.desired) {
				t.Errorf("the desired annotations were changed to %v", desired.Annotations)
			}
		})
	}
}

// loadManagedObjects reads the six objects the operator manages for the Connector named key.
func loadManagedObjects(t *testing.T, c client.Client, key client.ObjectKey) map[string]client.Object {
	t.Helper()
	objects := map[string]client.Object{
		"ServiceAccount":      &corev1.ServiceAccount{},
		"Deployment":          &appsv1.Deployment{},
		"Service":             &corev1.Service{},
		"NetworkPolicy":       &networkingv1.NetworkPolicy{},
		"PodDisruptionBudget": &policyv1.PodDisruptionBudget{},
		"ServiceMonitor":      &monitoringv1.ServiceMonitor{},
	}
	for kind, obj := range objects {
		if err := c.Get(context.Background(), key, obj); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	return objects
}

// newServiceMonitorClient returns a fake client of a cluster that serves ServiceMonitors.
func newServiceMonitorClient(t *testing.T, conn *otilmv1alpha1.Connector) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	builder := runtime.NewSchemeBuilder(
		clientgoscheme.AddToScheme, otilmv1alpha1.AddToScheme, monitoringv1.AddToScheme)
	if err := builder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(serviceMonitorGK.WithVersion("v1"), meta.RESTScopeNamespace)
	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(conn).Build()
}

func addForeignAnnotation(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	annotations := obj.GetAnnotations()
	annotations[testForeignKey] = testForeignValue
	obj.SetAnnotations(annotations)
	if err := c.Update(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

func TestRemovedAnnotationsLeaveEveryObject(t *testing.T) {
	conn := newConnector("annotations", "default")
	conn.UID = "connector-uid"
	conn.Spec.CommonAnnotations = map[string]string{testCommonKey: testCommonValue}
	conn.Spec.ServiceAccount = &otilmv1alpha1.ConnectorServiceAccountSpec{
		Annotations: map[string]string{testAccountKey: "reader"},
	}
	conn.Spec.Lifecycle = &otilmv1alpha1.LifecycleSpec{PodDisruptionBudget: &otilmv1alpha1.PDBSpec{Enabled: true}}
	conn.Spec.Metrics = &otilmv1alpha1.MetricsSpec{
		Enabled: true, ServiceMonitor: &otilmv1alpha1.ServiceMonitorSpec{Enabled: true},
	}
	key := client.ObjectKeyFromObject(conn)
	c := newServiceMonitorClient(t, conn)
	r := &Reconciler{
		Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10),
		CommonMetadata: connbuilder.CommonMetadata{Annotations: map[string]string{testGlobalKey: testCommonValue}},
	}
	reconcile := func() {
		t.Helper()
		err := r.reconcileChildResources(context.Background(), ctrl.Request{NamespacedName: key}, conn, "checksum")
		if err != nil {
			t.Fatal(err)
		}
	}

	reconcile()
	for kind, obj := range loadManagedObjects(t, c, key) {
		want := map[string]string{
			testCommonKey: testCommonValue, testGlobalKey: testCommonValue,
			appliedAnnotation: testGlobalKey + "," + testCommonKey,
		}
		if kind == "ServiceAccount" {
			want[testAccountKey] = "reader"
			want[appliedAnnotation] = testGlobalKey + "," + testAccountKey + "," + testCommonKey
		}
		if got := obj.GetAnnotations(); !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", kind, got, want)
		}
		addForeignAnnotation(t, c, obj)
	}

	before := loadManagedObjects(t, c, key)
	reconcile()
	for kind, obj := range loadManagedObjects(t, c, key) {
		if obj.GetResourceVersion() != before[kind].GetResourceVersion() {
			t.Errorf("%s: an unchanged connector caused a write", kind)
		}
	}
	template := before["Deployment"].(*appsv1.Deployment).Spec.Template
	if _, ok := template.Annotations[appliedAnnotation]; ok {
		t.Error("the pod template carries the record")
	}

	conn.Spec.CommonAnnotations = nil
	conn.Spec.ServiceAccount = nil
	r.CommonMetadata = connbuilder.CommonMetadata{}
	reconcile()
	want := map[string]string{testForeignKey: testForeignValue}
	for kind, obj := range loadManagedObjects(t, c, key) {
		if got := obj.GetAnnotations(); !maps.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", kind, got, want)
		}
	}
}
