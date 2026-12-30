/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/monitoring"
)

func existingServiceAccount(name string) *otilmv1alpha1.ConnectorServiceAccountSpec {
	return &otilmv1alpha1.ConnectorServiceAccountSpec{Create: ptr.To(false), Name: ptr.To(name)}
}

// setServiceAccount writes spec.serviceAccount on the Connector, retrying on conflicts.
func setServiceAccount(key types.NamespacedName, spec *otilmv1alpha1.ConnectorServiceAccountSpec) {
	EventuallyWithOffset(1, func(g Gomega) {
		var c otilmv1alpha1.Connector
		g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
		c.Spec.ServiceAccount = spec
		g.Expect(k8sClient.Update(ctx, &c)).To(Succeed())
	}, timeout, interval).Should(Succeed())
}

func podServiceAccount(g Gomega, key types.NamespacedName) string {
	var dep appsv1.Deployment
	g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
	return dep.Spec.Template.Spec.ServiceAccountName
}

func expectMissingServiceAccount(key types.NamespacedName, name string) {
	EventuallyWithOffset(1, func(g Gomega) {
		var c otilmv1alpha1.Connector
		g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
		g.Expect(c.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseFailed))
		for conditionType, status := range map[string]metav1.ConditionStatus{
			condDegraded: metav1.ConditionTrue, condAvailable: metav1.ConditionFalse,
		} {
			condition := meta.FindStatusCondition(c.Status.Conditions, conditionType)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(status))
			g.Expect(condition.Reason).To(Equal(monitoring.ReasonMissingServiceAccount))
			g.Expect(condition.Message).To(ContainSubstring(name))
		}
	}, timeout, interval).Should(Succeed())
}

var _ = Describe("Connector with an existing ServiceAccount", func() {
	const accountName = "workload-identity"

	It("uses the ServiceAccount and leaves it unchanged", func() {
		ns := createTestNamespace("test-sa-existing")
		key := types.NamespacedName{Name: "sa-existing", Namespace: ns}
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name: accountName, Namespace: ns, Labels: map[string]string{"owner": "user"},
		}}
		Expect(k8sClient.Create(ctx, account)).To(Succeed())

		conn := newConnector(key.Name, ns)
		conn.Spec.ServiceAccount = existingServiceAccount(accountName)
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())
		waitForReconcile(key)

		Expect(podServiceAccount(Default, key)).To(Equal(accountName))
		var live corev1.ServiceAccount
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: accountName, Namespace: ns}, &live)).To(Succeed())
		Expect(live.ResourceVersion).To(Equal(account.ResourceVersion))
		Expect(k8sClient.Get(ctx, key, &live)).NotTo(Succeed(), "no ServiceAccount is created for the connector")
	})

	It("reports a missing ServiceAccount, keeps the Deployment and continues when it appears", func() {
		ns := createTestNamespace("test-sa-missing")
		key := types.NamespacedName{Name: "sa-missing", Namespace: ns}
		Expect(k8sClient.Create(ctx, newConnector(key.Name, ns))).To(Succeed())
		waitForReconcile(key)

		setServiceAccount(key, existingServiceAccount(accountName))
		expectMissingServiceAccount(key, accountName)
		Expect(podServiceAccount(Default, key)).To(Equal(key.Name))

		Expect(k8sClient.Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName, Namespace: ns},
		})).To(Succeed())
		// Well under requeueDelay, so only the watch can explain the reconcile.
		Eventually(func(g Gomega) {
			g.Expect(podServiceAccount(g, key)).To(Equal(accountName))
			var c otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
			g.Expect(c.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseDeploying))
			g.Expect(meta.FindStatusCondition(c.Status.Conditions, condDegraded)).To(BeNil())
			g.Expect(meta.FindStatusCondition(c.Status.Conditions, condAvailable)).To(BeNil())
		}, 10*time.Second, interval).Should(Succeed())
	})

	It("removes only its owner reference from a ServiceAccount it managed before", func() {
		ns := createTestNamespace("test-sa-release")
		key := types.NamespacedName{Name: "sa-release", Namespace: ns}
		Expect(k8sClient.Create(ctx, newConnector(key.Name, ns))).To(Succeed())
		waitForReconcile(key)

		var account corev1.ServiceAccount
		Expect(k8sClient.Get(ctx, key, &account)).To(Succeed())
		Expect(account.OwnerReferences).To(HaveLen(1))
		other := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid"}
		account.OwnerReferences = append(account.OwnerReferences, other)
		Expect(k8sClient.Update(ctx, &account)).To(Succeed())
		labels := account.Labels

		setServiceAccount(key, existingServiceAccount(key.Name))
		Eventually(func(g Gomega) {
			var released corev1.ServiceAccount
			g.Expect(k8sClient.Get(ctx, key, &released)).To(Succeed())
			g.Expect(released.OwnerReferences).To(Equal([]metav1.OwnerReference{other}))
			g.Expect(released.Labels).To(Equal(labels))
			g.Expect(released.Annotations).To(Equal(map[string]string{testGlobalKey: testCommonValue}))
		}, timeout, interval).Should(Succeed())
	})

	It("releases a ServiceAccount it managed before while a referenced Secret is missing", func() {
		ns := createTestNamespace("test-sa-release-secret")
		key := types.NamespacedName{Name: "sa-release-secret", Namespace: ns}
		Expect(k8sClient.Create(ctx, newConnector(key.Name, ns))).To(Succeed())
		waitForReconcile(key)

		Eventually(func(g Gomega) {
			var c otilmv1alpha1.Connector
			g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
			c.Spec.ServiceAccount = existingServiceAccount(key.Name)
			c.Spec.SecretRefs = []otilmv1alpha1.SecretRef{{Name: "absent", Type: otilmv1alpha1.RefTypeEnv}}
			g.Expect(k8sClient.Update(ctx, &c)).To(Succeed())
		}, timeout, interval).Should(Succeed())

		Eventually(func(g Gomega) {
			var released corev1.ServiceAccount
			g.Expect(k8sClient.Get(ctx, key, &released)).To(Succeed())
			g.Expect(released.OwnerReferences).To(BeEmpty())
		}, timeout, interval).Should(Succeed())
	})

	It("releases a ServiceAccount it managed before when the Connector is deleted", func() {
		conn := newConnector("sa-release-delete", "default")
		conn.UID = "connector-uid"
		conn.Finalizers = []string{finalizerName}
		conn.Spec.ServiceAccount = existingServiceAccount(accountName)
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: accountName, Namespace: conn.Namespace}}
		Expect(ctrl.SetControllerReference(conn, account, scheme.Scheme)).To(Succeed())
		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(conn, account).Build()
		Expect(fakeClient.Delete(ctx, conn)).To(Succeed())

		reconciler := &Reconciler{Client: fakeClient, Scheme: scheme.Scheme, Recorder: record.NewFakeRecorder(1)}
		_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(conn)})
		Expect(err).NotTo(HaveOccurred())

		var released corev1.ServiceAccount
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(account), &released)).To(Succeed())
		Expect(released.OwnerReferences).To(BeEmpty())
		Expect(apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(conn), conn))).To(BeTrue())
	})
})
