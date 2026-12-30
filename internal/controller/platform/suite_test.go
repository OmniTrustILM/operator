/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"context"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/controller/internal/testenv"
	"github.com/OmniTrustILM/operator/internal/registration"
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	ctx       context.Context
	cancel    context.CancelFunc
	testEnv   *envtest.Environment
	cfg       *rest.Config
	k8sClient client.Client
	mgr       ctrl.Manager
	mgrDone   chan struct{}
	// fakeCaps is the capability detector the suite injects into the reconciler so
	// edge-gating specs control which upstream CRDs (cert-manager / Gateway API)
	// appear "served" — envtest itself loads only the operator's own CRDs, so the
	// real RESTMapper would report all of them absent.
	fakeCaps *fakeDetector
	// fakeOIDC is the OIDC registrar the suite injects so OIDC-wiring specs drive the
	// outcome (success / transient error) and assert the captured config WITHOUT a live
	// Keycloak or Core. It records every call for assertions.
	fakeOIDC *fakeOIDCRegistrar
)

// testOperatorNamespace is the namespace the suite's reconciler admits the operator from.
const testOperatorNamespace = "ilm-operator-system"

// oidcCall captures one FetchClientSecret invocation for assertions.
type oidcCall struct {
	keycloakBaseURL string
	realm           string
	adminUsername   string
	adminPassword   string
	clientID        string
}

// realmUserCall captures one EnsureRealmUser invocation for assertions.
type realmUserCall struct {
	keycloakBaseURL string
	realm           string
	adminUsername   string
	adminPassword   string
	user            registration.RealmUser
}

// mcpRealmCall captures one EnsureMCPRealm invocation for assertions.
type mcpRealmCall struct {
	keycloakBaseURL string
	realm           string
	adminUsername   string
	adminPassword   string
	spec            registration.MCPRealmSpec
}

// fakeOIDCRegistrar is a goroutine-safe registration.OIDCRegistrar stand-in: specs configure
// the outcome under a lock before creating a Platform and
// read the recorded calls after. It returns a canned client secret on success (the value the
// reconciler relays into the operator-owned OIDC client Secret), and records EnsureRealmUser
// calls for the password-admin specs. EnsureMCPRealm returns the configured MCP secret and error;
// RemoveMCPCIMD counts its calls and returns the configured error.
type fakeOIDCRegistrar struct {
	mu              sync.Mutex
	err             error
	secret          string
	calls           []oidcCall
	userErr         error
	userCalls       []realmUserCall
	mcpSecret       string
	mcpErr          error
	removeCIMDErr   error
	removeCIMDCalls int
}

func newFakeOIDCRegistrar() *fakeOIDCRegistrar {
	return &fakeOIDCRegistrar{secret: "fake-kc-client-secret", mcpSecret: testMCPClientSecretValue}
}

// FetchClientSecret records the call and returns the configured secret/outcome.
func (f *fakeOIDCRegistrar) FetchClientSecret(_ context.Context, keycloakBaseURL, realm, adminUsername, adminPassword, clientID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, oidcCall{keycloakBaseURL, realm, adminUsername, adminPassword, clientID})
	if f.err != nil {
		return "", f.err
	}
	return f.secret, nil
}

// EnsureRealmUser records the call and returns the configured user-outcome.
func (f *fakeOIDCRegistrar) EnsureRealmUser(_ context.Context, keycloakBaseURL, realm, adminUsername, adminPassword string, user registration.RealmUser) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userCalls = append(f.userCalls, realmUserCall{keycloakBaseURL, realm, adminUsername, adminPassword, user})
	return f.userErr
}

// EnsureMCPRealm returns the configured MCP client secret and error.
func (f *fakeOIDCRegistrar) EnsureMCPRealm(_ context.Context, _, _, _, _ string, _ registration.MCPRealmSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mcpSecret, f.mcpErr
}

// RemoveMCPCIMD counts the call and returns the configured error.
func (f *fakeOIDCRegistrar) RemoveMCPCIMD(_ context.Context, _, _, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCIMDCalls++
	return f.removeCIMDErr
}

// setOutcome configures the next (and subsequent) FetchClientSecret return value.
func (f *fakeOIDCRegistrar) setOutcome(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// setUserOutcome configures the next (and subsequent) EnsureRealmUser return value.
func (f *fakeOIDCRegistrar) setUserOutcome(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userErr = err
}

// setMCPOutcome configures the next (and subsequent) EnsureMCPRealm return values.
func (f *fakeOIDCRegistrar) setMCPOutcome(secret string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mcpSecret, f.mcpErr = secret, err
}

// callCount returns how many times FetchClientSecret has been invoked for p. The suite's manager
// keeps reconciling the Platforms of other specs, so their calls must not count.
func (f *fakeOIDCRegistrar) callCount(p *otilmv1alpha1.Platform) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	url := new(Reconciler).keycloakBaseURL(p)
	count := 0
	for _, c := range f.calls {
		if c.keycloakBaseURL == url {
			count++
		}
	}
	return count
}

// userCallCount returns how many times EnsureRealmUser has been invoked for p.
func (f *fakeOIDCRegistrar) userCallCount(p *otilmv1alpha1.Platform) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	url := new(Reconciler).keycloakBaseURL(p)
	count := 0
	for _, c := range f.userCalls {
		if c.keycloakBaseURL == url {
			count++
		}
	}
	return count
}

// fakeDetector is a goroutine-safe capabilities.Detector stand-in keyed by API
// group. The manager runs the reconciler in a background goroutine, so specs mutate
// availability under a lock before creating a Platform. Unknown groups default to
// absent, matching envtest reality.
type fakeDetector struct {
	mu        sync.Mutex
	available map[string]bool
}

func newFakeDetector() *fakeDetector { return &fakeDetector{available: map[string]bool{}} }

// setGroup marks an API group available or absent for subsequent detections. Specs mark
// groups absent unless they install the group's CRDs themselves (envtest serves only the
// operator's own).
func (f *fakeDetector) setGroup(group string, available bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.available[group] = available
}

// Available reports the configured availability for the GroupKind's group.
func (f *fakeDetector) Available(gk schema.GroupKind, _ ...string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available[gk.Group], nil
}

func TestPlatformController(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Platform Controller Suite")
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

	// Start a controller manager with the Platform Reconciler so watches and
	// reconciliation loops run automatically during tests.
	mgr, err = ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme.Scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0", // disable metrics listener in tests
		},
	})
	Expect(err).NotTo(HaveOccurred())

	fakeCaps = newFakeDetector()
	fakeOIDC = newFakeOIDCRegistrar()
	err = (&Reconciler{
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Capabilities:  fakeCaps,                                // injected so SetupWithManager won't overwrite it with the real mapper
		OIDCRegistrar: fakeOIDC,                                // injected so OIDC-wiring specs drive the outcome
		BrokerAdmins:  fakeBrokerAdmins.factory,                // injected so no drain ever opens a socket from a test
		Recorder:      mgr.GetEventRecorderFor("ilm-operator"), //nolint:staticcheck // the controller-runtime record.EventRecorder API is intentionally retained (the newer events.EventRecorder is not adopted)
		// The default-deny admits the operator from this namespace.
		OperatorNamespace: testOperatorNamespace,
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
	// A manager still shutting down holds kube-apiserver past envtest's stop timeout.
	Eventually(mgrDone, "1m").Should(BeClosed())
	Expect(testEnv.Stop()).To(Succeed())
})
