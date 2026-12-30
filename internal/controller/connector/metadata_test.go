/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

const (
	testCommonKey        = "example.com/team"
	testGlobalKey        = "example.com/fleet"
	testForeignKey       = "example.com/foreign"
	testCommonValue      = "pki"
	testForeignValue     = "kept"
	testCommonMetadataCR = "common-metadata"
)

var _ = Describe("Connector common metadata", func() {
	It("reaches every object, keeps foreign annotations and drops what is removed", func() {
		ns := createTestNamespace("test-common-metadata")
		key := types.NamespacedName{Name: testCommonMetadataCR, Namespace: ns}
		conn := newConnector(key.Name, ns)
		conn.Spec.CommonLabels = map[string]otilmv1alpha1.LabelValue{testCommonKey: testCommonValue}
		conn.Spec.CommonAnnotations = map[string]string{testCommonKey: testCommonValue}
		conn.Spec.Lifecycle = &otilmv1alpha1.LifecycleSpec{PodDisruptionBudget: &otilmv1alpha1.PDBSpec{Enabled: true}}
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())

		objects := func() []client.Object {
			return []client.Object{
				&corev1.ServiceAccount{}, &appsv1.Deployment{}, &corev1.Service{},
				&networkingv1.NetworkPolicy{}, &policyv1.PodDisruptionBudget{},
			}
		}
		for _, obj := range objects() {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				g.Expect(obj.GetLabels()).To(HaveKeyWithValue(testCommonKey, testCommonValue))
				g.Expect(obj.GetLabels()).To(HaveKeyWithValue(testGlobalKey, testCommonValue))
				g.Expect(obj.GetAnnotations()).To(HaveKeyWithValue(testCommonKey, testCommonValue))
				g.Expect(obj.GetAnnotations()).To(HaveKeyWithValue(testGlobalKey, testCommonValue))
			}, timeout, interval).Should(Succeed())
		}
		var deploy appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &deploy)).To(Succeed())
		Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(testCommonKey, testCommonValue))
		Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue(testGlobalKey, testCommonValue))
		Expect(deploy.Spec.Selector.MatchLabels).NotTo(HaveKey(testCommonKey))

		for _, obj := range objects() {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				annotations := obj.GetAnnotations()
				annotations[testForeignKey] = testForeignValue
				obj.SetAnnotations(annotations)
				g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			}, timeout, interval).Should(Succeed())
		}

		Eventually(func(g Gomega) {
			var c otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
			c.Spec.CommonLabels = nil
			c.Spec.CommonAnnotations = nil
			g.Expect(k8sClient.Update(ctx, &c)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		waitForReconcile(key)

		for _, obj := range objects() {
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
				g.Expect(obj.GetLabels()).NotTo(HaveKey(testCommonKey))
				g.Expect(obj.GetAnnotations()).NotTo(HaveKey(testCommonKey))
				g.Expect(obj.GetAnnotations()).To(HaveKeyWithValue(testGlobalKey, testCommonValue))
				g.Expect(obj.GetAnnotations()).To(HaveKeyWithValue(testForeignKey, testForeignValue))
			}, timeout, interval).Should(Succeed())
		}
	})
})
