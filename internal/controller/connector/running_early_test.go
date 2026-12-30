/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"net/http"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/monitoring"
)

var _ = Describe("Connector phase while a call is pending", func() {
	// expectPhase waits for less time than a pending call may take.
	expectPhase := func(key types.NamespacedName, phase otilmv1alpha1.ConnectorPhase) *otilmv1alpha1.Connector {
		GinkgoHelper()
		var conn otilmv1alpha1.Connector
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
			g.Expect(conn.Status.Phase).To(Equal(phase))
		}, 10*time.Second, interval).Should(Succeed())
		return &conn
	}

	// createReady creates the connector, waits until it is Deploying and reports its Deployment ready.
	createReady := func(conn *otilmv1alpha1.Connector) types.NamespacedName {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, conn))).To(Succeed()) })
		key := types.NamespacedName{Name: conn.Name, Namespace: conn.Namespace}
		expectPhase(key, otilmv1alpha1.ConnectorPhaseDeploying)
		setReplicasReady(key)
		return key
	}

	// expectRejected waits for the Degraded condition of a refused registration.
	expectRejected := func(key types.NamespacedName) *metav1.Condition {
		GinkgoHelper()
		var failure *metav1.Condition
		Eventually(func(g Gomega) {
			var conn otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
			failure = meta.FindStatusCondition(conn.Status.Conditions, condDegraded)
			g.Expect(failure).NotTo(BeNil())
			g.Expect(failure.Reason).To(Equal(monitoring.ReasonRegistrationFailed))
		}, timeout, interval).Should(Succeed())
		return failure
	}

	// expectRegistered waits for the UUID and for the Degraded condition to report no failure.
	expectRegistered := func(key types.NamespacedName) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			var conn otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &conn)).To(Succeed())
			g.Expect(conn.Status.Registration).NotTo(BeNil())
			g.Expect(conn.Status.Registration.UUID).To(Equal("uuid-v2"))
			g.Expect(meta.IsStatusConditionFalse(conn.Status.Conditions, condDegraded)).To(BeTrue())
			g.Expect(meta.FindStatusCondition(conn.Status.Conditions, condHealthy).Reason).NotTo(Equal(reasonNotRunning))
		}, timeout, interval).Should(Succeed())
	}

	registrationAt := func(platform *fakePlatform) *otilmv1alpha1.RegistrationSpec {
		return &otilmv1alpha1.RegistrationSpec{
			PlatformURL: platform.server.URL, Name: testConnectorName, AuthType: otilmv1alpha1.AuthTypeNone,
		}
	}

	// newWaitingPlatform is a platform that holds back its answer to every request after the first
	// refused ones, until the returned function is called, at the latest on cleanup.
	newWaitingPlatform := func(refused int) (*fakePlatform, func()) {
		answered := make(chan struct{})
		platform := newFakePlatform(func(_ string, n int) int {
			if n <= refused {
				return http.StatusBadRequest
			}
			<-answered
			return http.StatusOK
		})
		// Registered after the server's own cleanup, so it runs first: closing waits for open requests.
		answer := sync.OnceFunc(func() { close(answered) })
		DeferCleanup(answer)
		return platform, answer
	}

	It("is Running before the platform answers, and the connector is registered once", func() {
		platform, answer := newWaitingPlatform(0)
		conn := newConnector("early-platform", createTestNamespace("test-early-platform"))
		conn.Spec.Registration = registrationAt(platform)
		key := createReady(conn)

		Eventually(platform.received, timeout, interval).Should(HaveLen(1))
		running := expectPhase(key, otilmv1alpha1.ConnectorPhaseRunning)
		Expect(running.Status.Registration).To(BeNil())
		Expect(running.Status.ReadyReplicas).To(Equal(int32(1)))
		Expect(meta.IsStatusConditionTrue(running.Status.Conditions, condAvailable)).To(BeTrue())

		answer()
		expectRegistered(key)
		Consistently(platform.received, 2*time.Second, interval).Should(HaveLen(1))

		var events corev1.EventList
		Expect(k8sClient.List(ctx, &events, client.InNamespace(key.Namespace))).To(Succeed())
		recovered := int32(0)
		for _, event := range events.Items {
			if event.Reason == monitoring.ReasonRecovered {
				recovered += event.Count
			}
		}
		Expect(recovered).To(Equal(int32(1)))
	})

	It("is Running before the health check ends", func() {
		conn := newConnector("early-health", createTestNamespace("test-early-health"))
		conn.Spec.HealthCheck = &otilmv1alpha1.HealthCheckSpec{PeriodSeconds: 60, TimeoutSeconds: 30}
		connectors.hang(conn, v2HealthPath)
		key := createReady(conn)

		running := expectPhase(key, otilmv1alpha1.ConnectorPhaseRunning)
		healthy := meta.FindStatusCondition(running.Status.Conditions, condHealthy)
		Expect(healthy).NotTo(BeNil())
		Expect(healthy.Status).To(Equal(metav1.ConditionUnknown))
	})

	It("keeps an earlier registration failure until the platform answers again", func() {
		platform, answer := newWaitingPlatform(1)
		conn := newConnector("early-failure", createTestNamespace("test-early-failure"))
		conn.Spec.Registration = registrationAt(platform)
		key := createReady(conn)

		failure := expectRejected(key)

		By("replacing the pod after a change of the registration")
		Eventually(func(g Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation}
			g.Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		expectPhase(key, otilmv1alpha1.ConnectorPhaseDeploying)
		Eventually(func(g Gomega) {
			var live otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &live)).To(Succeed())
			live.Spec.Registration.Name = "corrected-name"
			g.Expect(k8sClient.Update(ctx, &live)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		setReplicasReady(key)

		Eventually(platform.received, timeout, interval).Should(HaveLen(2))
		running := expectPhase(key, otilmv1alpha1.ConnectorPhaseRunning)
		degraded := meta.FindStatusCondition(running.Status.Conditions, condDegraded)
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Message).To(Equal(failure.Message))
		Expect(degraded.LastTransitionTime.Equal(&failure.LastTransitionTime)).To(BeTrue())

		answer()
		expectRegistered(key)
	})

	It("shows a registration failure again that a failure of the pods had replaced", func() {
		platform, _ := newWaitingPlatform(1)
		conn := newConnector("early-masked", createTestNamespace("test-early-masked"))
		conn.Spec.Registration = registrationAt(platform)
		conn.Spec.HealthCheck = &otilmv1alpha1.HealthCheckSpec{PeriodSeconds: 60, TimeoutSeconds: 30}
		key := createReady(conn)
		expectRejected(key)

		Eventually(func(g Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			dep.Status = appsv1.DeploymentStatus{
				ObservedGeneration: dep.Generation,
				Conditions: []appsv1.DeploymentCondition{
					{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate"},
				},
			}
			g.Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		expectPhase(key, otilmv1alpha1.ConnectorPhaseFailed)

		connectors.hang(conn, v2HealthPath)
		setReplicasReady(key)
		running := expectPhase(key, otilmv1alpha1.ConnectorPhaseRunning)
		degraded := meta.FindStatusCondition(running.Status.Conditions, condDegraded)
		Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
		Expect(degraded.Reason).To(Equal(monitoring.ReasonRegistrationFailed))
	})
})
