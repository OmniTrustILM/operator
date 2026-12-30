/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/OmniTrustILM/operator/internal/controller/internal/testenv"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	ctx        context.Context
	cancel     context.CancelFunc
	testEnv    *envtest.Environment
	cfg        *rest.Config
	k8sClient  client.Client
	mgr        ctrl.Manager
	mgrDone    chan struct{}
	connectors *fakeConnectors
)

// testOperatorNamespace is the namespace the suite's reconciler admits the operator from.
const testOperatorNamespace = "ilm-operator-system"

func TestConnectorController(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Connector Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	var err error
	cfg, testEnv, err = testenv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// Start a controller manager with the Reconciler so watches and
	// reconciliation loops run automatically during tests.
	mgr, err = ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0", // disable metrics listener in tests
		},
	})
	Expect(err).NotTo(HaveOccurred())

	connectors = newFakeConnectors()
	err = (&Reconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Recorder:          mgr.GetEventRecorderFor("connector-controller"), //nolint:staticcheck
		APIReader:         mgr.GetAPIReader(),
		HealthClient:      connectors.client(),
		OperatorNamespace: testOperatorNamespace,
		CommonMetadata: connbuilder.CommonMetadata{
			Labels:      map[string]string{testGlobalKey: testCommonValue},
			Annotations: map[string]string{testGlobalKey: testCommonValue},
		},
	}).SetupWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	mgrDone = make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(mgrDone)
		Expect(mgr.Start(ctx)).To(Succeed())
	}()
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	cancel()
	connectors.close()
	// A manager still shutting down holds kube-apiserver past envtest's stop timeout.
	Eventually(mgrDone, "1m").Should(BeClosed())
	Expect(testEnv.Stop()).To(Succeed())
})
