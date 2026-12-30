/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// setReplicas changes spec.replicas of a live Connector.
func setReplicas(key types.NamespacedName, replicas int32) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var conn otilmv1alpha1.Connector
		g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
		conn.Spec.Replicas = ptr.To(replicas)
		g.Expect(k8sClient.Update(ctx, &conn)).To(Succeed())
	}, timeout, interval).Should(Succeed())
}

// expectScaledDown waits for the ScaledDown phase and the conditions that go with it.
func expectScaledDown(key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var conn otilmv1alpha1.Connector
		g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
		g.Expect(conn.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseScaledDown))
		for _, conditionType := range []string{condAvailable, condProgressing, condDegraded} {
			condition := meta.FindStatusCondition(conn.Status.Conditions, conditionType)
			g.Expect(condition).NotTo(BeNil(), conditionType)
			g.Expect(condition.Status).To(Equal(metav1.ConditionFalse), conditionType)
			g.Expect(condition.Reason).To(Equal(reasonScaledToZero), conditionType)
			g.Expect(condition.ObservedGeneration).To(Equal(conn.Generation), conditionType)
		}
	}, timeout, interval).Should(Succeed())
}

var _ = Describe("Connector scaled to zero", func() {
	It("reports a connector created with zero replicas as ScaledDown and schedules no check", func() {
		conn := newConnector("created-at-zero", createTestNamespace("test-created-at-zero"))
		conn.Spec.Replicas = ptr.To(int32(0))
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())
		key := types.NamespacedName{Name: conn.Name, Namespace: conn.Namespace}
		expectScaledDown(key)
		expectHealthy(key, metav1.ConditionUnknown, reasonNotRunning)

		reconciler := &Reconciler{
			Client:    k8sClient,
			Scheme:    mgr.GetScheme(),
			Recorder:  record.NewFakeRecorder(10),
			APIReader: k8sClient,
		}
		Eventually(func(g Gomega) {
			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(ctrl.Result{}))
		}, timeout, interval).Should(Succeed())
	})

	It("follows a Running connector down to zero and back", func() {
		key := createRunning(newConnector("down-and-up", createTestNamespace("test-down-and-up")))

		setReplicas(key, 0)
		Eventually(func(g Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			g.Expect(dep.Spec.Replicas).To(HaveValue(BeZero()))
			dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation}
			g.Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		expectScaledDown(key)

		setReplicas(key, 1)
		Eventually(func(g Gomega) {
			var conn otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
			g.Expect(conn.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseDeploying))
			for _, condition := range conn.Status.Conditions {
				g.Expect(condition.Reason).NotTo(Equal(reasonScaledToZero), condition.Type)
			}
		}, timeout, interval).Should(Succeed())

		setReplicasReady(key)
		Eventually(func(g Gomega) {
			var conn otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
			g.Expect(conn.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseRunning))
		}, timeout, interval).Should(Succeed())
	})

	It("clears a missing Secret reported before the connector was scaled to zero", func() {
		conn := newConnector("failed-to-zero", createTestNamespace("test-failed-to-zero"))
		conn.Spec.SecretRefs = []otilmv1alpha1.SecretRef{{Name: "absent", Type: otilmv1alpha1.RefTypeEnv}}
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())
		key := types.NamespacedName{Name: conn.Name, Namespace: conn.Namespace}
		Eventually(func(g Gomega) {
			var live otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &live)).To(Succeed())
			g.Expect(live.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseFailed))
			live.Spec.SecretRefs = nil
			live.Spec.Replicas = ptr.To(int32(0))
			g.Expect(k8sClient.Update(ctx, &live)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		expectScaledDown(key)
	})
})
