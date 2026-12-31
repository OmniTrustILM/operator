/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/monitoring"
	"github.com/OmniTrustILM/operator/internal/registration"
)

const (
	v1 = otilmv1alpha1.ConnectorVersionV1
	v2 = otilmv1alpha1.ConnectorVersionV2

	legacyName = "legacy-connector"
)

// fakePlatform records registration requests. answer picks the HTTP status of the nth request
// (from 1) for a version.
type fakePlatform struct {
	server *httptest.Server
	answer func(version string, n int) int
	// errorBody is the body of every answer other than 200.
	errorBody string

	mu       sync.Mutex
	requests []registration.Request
}

func newFakePlatform(answer func(version string, n int) int) *fakePlatform {
	p := &fakePlatform{answer: answer}
	p.server = httptest.NewServer(http.HandlerFunc(p.serve))
	DeferCleanup(p.server.Close)
	return p
}

func (p *fakePlatform) serve(w http.ResponseWriter, r *http.Request) {
	var req registration.Request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	n := 0
	for _, seen := range p.requests {
		if seen.Version == req.Version {
			n++
		}
	}
	p.mu.Unlock()

	if code := p.answer(req.Version, n); code != http.StatusOK {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(p.errorBody))
		return
	}
	_ = json.NewEncoder(w).Encode(registration.Response{UUID: "uuid-" + req.Version, Name: req.Name, Status: "connected"})
}

// received lists "version:name" of every request so far.
func (p *fakePlatform) received() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.requests))
	for _, r := range p.requests {
		out = append(out, r.Version+":"+r.Name)
	}
	return out
}

func alwaysOK(string, int) int { return http.StatusOK }

var _ = Describe("Connector registration versions", func() {
	const connName = "reg-versions"

	spec := func(url string, versions ...otilmv1alpha1.RegistrationVersion) *otilmv1alpha1.RegistrationSpec {
		return &otilmv1alpha1.RegistrationSpec{
			PlatformURL: url,
			Name:        testConnectorName,
			AuthType:    otilmv1alpha1.AuthTypeNone,
			Versions:    versions,
		}
	}
	both := []otilmv1alpha1.RegistrationVersion{{Version: v1, Name: legacyName}, {Version: v2}}

	get := func(g Gomega, key types.NamespacedName) *otilmv1alpha1.Connector {
		var c otilmv1alpha1.Connector
		g.Expect(k8sClient.Get(ctx, key, &c)).To(Succeed())
		return &c
	}

	create := func(namespace string, reg *otilmv1alpha1.RegistrationSpec) types.NamespacedName {
		conn := newConnector(connName, createTestNamespace(namespace))
		conn.Spec.Registration = reg
		Expect(k8sClient.Create(ctx, conn)).To(Succeed())
		return types.NamespacedName{Name: connName, Namespace: namespace}
	}

	makeReady := func(key types.NamespacedName) {
		Eventually(func(g Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas = 1, 1, 1
			dep.Status.UpdatedReplicas, dep.Status.ObservedGeneration = 1, dep.Generation
			g.Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
		}, timeout, interval).Should(Succeed())
	}

	update := func(key types.NamespacedName, change func(*otilmv1alpha1.Connector)) {
		Eventually(func(g Gomega) {
			c := get(g, key)
			change(c)
			g.Expect(k8sClient.Update(ctx, c)).To(Succeed())
		}, timeout, interval).Should(Succeed())
	}

	// poke reconciles without a generation change.
	poke := func(key types.NamespacedName) {
		update(key, func(c *otilmv1alpha1.Connector) {
			c.Annotations = map[string]string{triggerAnnotation: time.Now().String()}
		})
	}

	setVersions := func(key types.NamespacedName, versions ...otilmv1alpha1.RegistrationVersion) {
		update(key, func(c *otilmv1alpha1.Connector) { c.Spec.Registration.Versions = versions })
	}

	// results maps each status entry to "uuid/status".
	results := func(c *otilmv1alpha1.Connector) map[otilmv1alpha1.ConnectorVersion]string {
		out := map[otilmv1alpha1.ConnectorVersion]string{}
		if c.Status.Registration != nil {
			for _, v := range c.Status.Registration.Versions {
				out[v.Version] = v.UUID + "/" + string(v.Status)
			}
		}
		return out
	}

	expectResults := func(key types.NamespacedName, want map[otilmv1alpha1.ConnectorVersion]string) {
		Eventually(func(g Gomega) {
			g.Expect(results(get(g, key))).To(Equal(want))
		}, timeout, interval).Should(Succeed())
	}

	degraded := func(c *otilmv1alpha1.Connector) *metav1.Condition {
		return meta.FindStatusCondition(c.Status.Conditions, condDegraded)
	}

	registeredV2 := map[otilmv1alpha1.ConnectorVersion]string{v2: "uuid-v2/connected"}
	registeredBoth := map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected", v2: "uuid-v2/connected"}

	It("registers v2 under the registration name by default, once", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-default", spec(platform.server.URL))
		makeReady(key)

		expectResults(key, registeredV2)
		poke(key)
		Consistently(platform.received, time.Second, interval).Should(Equal([]string{"v2:" + testConnectorName}))
		c := get(Default, key)
		Expect(c.Status.Registration.UUID).To(Equal("uuid-v2"))
		Expect(c.Status.Registration.Versions[0].Name).To(Equal(testConnectorName))
		Expect(c.Status.Registration.Versions[0].ObservedGeneration).To(Equal(c.Generation))
		Expect(c.Status.Registration.Versions[0].RegisteredAt).NotTo(BeNil())
		Expect(c.Status.Registration.Versions[0].PlatformURL).To(Equal(platform.server.URL))
	})

	It("registers v1 only", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-v1", spec(platform.server.URL, otilmv1alpha1.RegistrationVersion{Version: v1}))
		makeReady(key)

		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected"})
		Expect(platform.received()).To(Equal([]string{"v1:" + testConnectorName}))
	})

	It("registers both versions and shows the first one on top", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-both", spec(platform.server.URL, both...))
		makeReady(key)

		expectResults(key, registeredBoth)
		Expect(platform.received()).To(Equal([]string{"v1:" + legacyName, "v2:" + testConnectorName}))
		Expect(get(Default, key).Status.Registration.UUID).To(Equal("uuid-v1"))
	})

	It("keeps a rejected version until the spec changes, while the other registers", func() {
		platform := newFakePlatform(func(version string, n int) int {
			if version == "v1" && n == 1 {
				return http.StatusConflict
			}
			return http.StatusOK
		})
		key := create("reg-rejected", spec(platform.server.URL, both...))
		makeReady(key)

		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "/failed", v2: "uuid-v2/connected"})
		c := get(Default, key)
		Expect(c.Status.Registration.Status).To(Equal(otilmv1alpha1.RegistrationStatusFailed))
		Expect(c.Status.Registration.Versions[0].Message).To(Equal("registration failed with status 409"))
		Expect(degraded(c).Message).To(Equal("Registration failed: v1: registration failed with status 409"))
		since := degraded(c).LastTransitionTime

		time.Sleep(1100 * time.Millisecond)
		poke(key)
		Consistently(func(g Gomega) {
			g.Expect(platform.received()).To(HaveLen(2))
			current := degraded(get(g, key))
			g.Expect(current.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(current.LastTransitionTime).To(Equal(since))
		}, 2*time.Second, interval).Should(Succeed())

		update(key, func(c *otilmv1alpha1.Connector) { c.Spec.Registration.Versions[0].Name = "renamed" })
		expectResults(key, registeredBoth)
		Expect(platform.received()[2:]).To(Equal([]string{"v1:renamed"}))
		Eventually(func(g Gomega) {
			g.Expect(degraded(get(g, key)).Status).To(Equal(metav1.ConditionFalse))
		}, timeout, interval).Should(Succeed())
	})

	It("shows the reason of a refusal in the status, the condition and the event", func() {
		platform := newFakePlatform(func(string, int) int { return http.StatusConflict })
		platform.errorBody = `{"message":"Object of type 'Connector' identified by X already exists."}`
		key := create("reg-reason", spec(platform.server.URL))
		makeReady(key)

		const message = "registration failed with status 409: Object of type 'Connector' identified by X already exists."
		Eventually(func(g Gomega) {
			c := get(g, key)
			g.Expect(degraded(c)).NotTo(BeNil())
			g.Expect(degraded(c).Message).To(Equal("Registration failed: " + message))
			g.Expect(c.Status.Registration.Versions[0].Message).To(Equal(message))
			var events corev1.EventList
			g.Expect(k8sClient.List(ctx, &events, client.InNamespace(key.Namespace))).To(Succeed())
			g.Expect(events.Items).To(ContainElement(HaveField("Message", ContainSubstring(message))))
		}, timeout, interval).Should(Succeed())
		Expect(platform.received()).To(HaveLen(1))
	})

	It("sends the attributes as lists of values", func() {
		platform := newFakePlatform(alwaysOK)
		reg := spec(platform.server.URL)
		reg.AuthType = otilmv1alpha1.AuthTypeBasic
		reg.AuthAttributes = []otilmv1alpha1.RegistrationAttribute{
			{Name: "password", Content: apiextensionsv1.JSON{Raw: []byte(`{"secret":"s3cret"}`)}},
		}
		reg.CustomAttributes = []otilmv1alpha1.RegistrationAttribute{
			{Name: "since", Content: apiextensionsv1.JSON{Raw: []byte(`"2027-03-01"`)}, ContentType: "date"},
			{Name: "regions", Content: apiextensionsv1.JSON{Raw: []byte(`["eu","us"]`)}},
		}
		key := create("reg-attributes", reg)
		makeReady(key)

		expectResults(key, registeredV2)
		platform.mu.Lock()
		request := platform.requests[0]
		platform.mu.Unlock()
		Expect(request.AuthAttributes).To(Equal([]registration.Attr{
			{Name: "password", Content: []registration.AttrContent{{Data: json.RawMessage(`{"secret":"s3cret"}`)}}},
		}))
		Expect(request.CustomAttributes).To(Equal([]registration.Attr{
			{Name: "since", Version: "v3", Content: []registration.AttrContent{
				{ContentType: "date", Data: json.RawMessage(`"2027-03-01"`)},
			}},
			{Name: "regions", Version: "v3", Content: []registration.AttrContent{
				{ContentType: "string", Data: json.RawMessage(`"eu"`)},
				{ContentType: "string", Data: json.RawMessage(`"us"`)},
			}},
		}))
	})

	It("retries only the version that failed with a server error", func() {
		platform := newFakePlatform(func(version string, n int) int {
			if version == "v1" && n == 1 {
				return http.StatusInternalServerError
			}
			return http.StatusOK
		})
		key := create("reg-retry", spec(platform.server.URL, both...))
		makeReady(key)

		expectResults(key, registeredBoth)
		Expect(platform.received()).To(Equal([]string{
			"v1:" + legacyName, "v2:" + testConnectorName, "v1:" + legacyName,
		}))
	})

	It("does not loop while the platform keeps failing", func() {
		platform := newFakePlatform(func(string, int) int { return http.StatusInternalServerError })
		key := create("reg-backoff", spec(platform.server.URL))
		makeReady(key)

		var since metav1.Time
		Eventually(func(g Gomega) {
			c := get(g, key)
			g.Expect(degraded(c)).NotTo(BeNil())
			g.Expect(degraded(c).Message).To(Equal("Registration failed: registration failed with status 500"))
			g.Expect(results(c)).To(Equal(map[otilmv1alpha1.ConnectorVersion]string{v2: "/"}))
			since = degraded(c).LastTransitionTime
		}, timeout, interval).Should(Succeed())

		Consistently(func(g Gomega) {
			c := get(g, key)
			g.Expect(degraded(c).Reason).To(Equal(monitoring.ReasonRegistrationFailed))
			g.Expect(degraded(c).LastTransitionTime).To(Equal(since))
			g.Expect(c.Status.ObservedGeneration).To(Equal(c.Generation))
		}, 8*time.Second, interval).Should(Succeed())
		Expect(len(platform.received())).To(BeNumerically("<=", 4))
	})

	It("treats a success answer without a uuid as a failure to retry", func() {
		var answersUUID atomic.Bool
		platform := newFakePlatform(func(string, int) int {
			if answersUUID.Load() {
				return http.StatusOK
			}
			return http.StatusNoContent
		})
		key := create("reg-no-uuid", spec(platform.server.URL))
		makeReady(key)

		Eventually(func(g Gomega) {
			g.Expect(degraded(get(g, key))).To(HaveField("Message", "Registration failed: the platform answered without a connector UUID"))
		}, timeout, interval).Should(Succeed())
		answersUUID.Store(true)
		expectResults(key, registeredV2)
	})

	It("waits for the delay before it retries, whatever reconciles in between", func() {
		platform := newFakePlatform(func(string, int) int { return http.StatusInternalServerError })
		key := create("reg-delay", spec(platform.server.URL))
		makeReady(key)
		Eventually(platform.received, timeout, interval).Should(HaveLen(1))

		for range 5 {
			poke(key)
		}
		Consistently(platform.received, 2*time.Second, interval).Should(HaveLen(1))
		result := get(Default, key).Status.Registration.Versions[0]
		Expect(result.FailedAttempts).To(Equal(int32(1)))
		Expect(result.NextAttemptAt).NotTo(BeNil())
	})

	It("keeps a UUID when the connector changes during the next registration", func() {
		var key types.NamespacedName
		platform := newFakePlatform(func(version string, _ int) int {
			if version == "v2" {
				defer GinkgoRecover()
				poke(key)
			}
			return http.StatusOK
		})
		key = create("reg-conflict", spec(platform.server.URL, both...))
		makeReady(key)

		expectResults(key, registeredBoth)
		Consistently(platform.received, time.Second, interval).Should(Equal([]string{
			"v1:" + legacyName, "v2:" + testConnectorName,
		}))
	})

	It("waits for the new pods before it registers a version added with them", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-rollout", spec(platform.server.URL))
		makeReady(key)
		expectResults(key, registeredV2)

		update(key, func(c *otilmv1alpha1.Connector) {
			c.Spec.Image.Tag = "with-v1"
			c.Spec.Registration.Versions = both
		})
		Eventually(func(g Gomega) {
			c := get(g, key)
			g.Expect(c.Status.ObservedGeneration).To(Equal(c.Generation))
			g.Expect(c.Status.Phase).To(Equal(otilmv1alpha1.ConnectorPhaseRunning))
		}, timeout, interval).Should(Succeed())
		Consistently(platform.received, time.Second, interval).Should(Equal([]string{"v2:" + testConnectorName}))

		makeReady(key)
		expectResults(key, registeredBoth)
	})

	It("sends the next version with the settings of a change made in between", func() {
		const renamed = "renamed-connector"
		var key types.NamespacedName
		platform := newFakePlatform(func(version string, _ int) int {
			if version == "v1" {
				defer GinkgoRecover()
				setVersions(key, otilmv1alpha1.RegistrationVersion{Version: v1, Name: legacyName},
					otilmv1alpha1.RegistrationVersion{Version: v2, Name: renamed})
			}
			return http.StatusOK
		})
		key = create("reg-edited", spec(platform.server.URL, both...))
		makeReady(key)

		expectResults(key, registeredBoth)
		Expect(platform.received()).To(Equal([]string{"v1:" + legacyName, "v2:" + renamed}))
	})

	It("does not repeat a rejection an older operator recorded", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-legacy-failed", spec(platform.server.URL))
		Eventually(func(g Gomega) {
			c := get(g, key)
			c.Status.Registration = &otilmv1alpha1.RegistrationStatus{Status: otilmv1alpha1.RegistrationStatusFailed}
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{
				Type: condDegraded, Status: metav1.ConditionTrue, Reason: monitoring.ReasonRegistrationFailed,
				ObservedGeneration: c.Generation, Message: "Registration failed: registration failed with status 409",
			})
			g.Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		makeReady(key)

		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v2: "/failed"})
		Consistently(platform.received, time.Second, interval).Should(BeEmpty())
		Expect(degraded(get(Default, key)).Message).To(Equal("Registration failed: registration failed with status 409"))
	})

	It("registers only the version added later", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-added", spec(platform.server.URL))
		makeReady(key)
		expectResults(key, registeredV2)

		setVersions(key, both...)
		expectResults(key, registeredBoth)
		Expect(platform.received()).To(Equal([]string{"v2:" + testConnectorName, "v1:" + legacyName}))
	})

	It("counts the status of an older operator as the v2 result", func() {
		platform := newFakePlatform(alwaysOK)
		key := create("reg-upgraded", spec(platform.server.URL))
		Eventually(func(g Gomega) {
			c := get(g, key)
			c.Status.Registration = &otilmv1alpha1.RegistrationStatus{
				UUID: "old-uuid", Status: otilmv1alpha1.RegistrationStatusConnected,
			}
			g.Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
		}, timeout, interval).Should(Succeed())
		makeReady(key)

		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v2: "old-uuid/connected"})
		Expect(platform.received()).To(BeEmpty())

		setVersions(key, both...)
		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected", v2: "old-uuid/connected"})
		Expect(platform.received()).To(Equal([]string{"v1:" + legacyName}))
	})

	It("keeps the uuid of a removed version and drops a removed failure", func() {
		platform := newFakePlatform(func(version string, _ int) int {
			if version == "v2" {
				return http.StatusBadRequest
			}
			return http.StatusOK
		})
		key := create("reg-removed", spec(platform.server.URL, both...))
		makeReady(key)
		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected", v2: "/failed"})

		setVersions(key, otilmv1alpha1.RegistrationVersion{Version: v1, Name: legacyName})
		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected"})

		setVersions(key, otilmv1alpha1.RegistrationVersion{Version: v2})
		expectResults(key, map[otilmv1alpha1.ConnectorVersion]string{v1: "uuid-v1/connected", v2: "/failed"})
		c := get(Default, key)
		Expect(c.Status.Registration.Versions[0].Version).To(Equal(v2), "listed versions come first")
		Expect(c.Status.Registration.UUID).To(BeEmpty())
		Expect(platform.received()).To(HaveLen(3))
	})

	It("reports a request that cannot be built without the platform URL", func() {
		key := create("reg-bad-url", spec("://secret-host"))
		makeReady(key)

		Eventually(func(g Gomega) {
			c := get(g, key)
			g.Expect(degraded(c)).NotTo(BeNil())
			g.Expect(degraded(c).Message).To(Equal("Registration failed: creating request: invalid platform URL"))
		}, timeout, interval).Should(Succeed())
	})
})
