/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// This spec is the correctness gate for the shipped Connector samples: it loads every
// curated config/samples/connector_*.yaml, applies it to the envtest apiserver, and
// asserts the apiserver ACCEPTS it — proving the sample uses only fields that exist
// in the CRD schema and passes its validation rules. A rejection means a sample
// drifted from the shipped surface and must be fixed (never relax the schema to fit
// a bad sample). The kustomize scaffolding stub (v1alpha1_connector.yaml) is excluded
// by the glob: its spec is intentionally empty.
var _ = Describe("Connector samples", func() {
	It("the apiserver accepts every config/samples/connector_*.yaml", func() {
		samples := connectorSampleFiles()
		Expect(samples).NotTo(BeEmpty(), "expected to find Connector sample files under config/samples")

		for i, path := range samples {
			obj, err := decodeConnectorSample(path)
			Expect(err).NotTo(HaveOccurred(), "failed to decode sample %s", path)
			Expect(obj.GetAPIVersion()).To(Equal("otilm.com/v1alpha1"), "sample %s has unexpected apiVersion", path)
			Expect(obj.GetKind()).To(Equal("Connector"), "sample %s is not a Connector", path)

			ns := freshConnectorSampleNS(i)
			obj.SetNamespace(ns)
			obj.SetResourceVersion("")

			Expect(k8sClient.Create(ctx, obj)).To(Succeed(),
				"apiserver REJECTED sample %s — fix the sample to match the shipped CRD schema", path)
		}
	})

	It("the OT PKI, timestamp-formatting and full samples carry the coordinates they document", func() {
		// These two ship PRIVATE-registry images and, for OT PKI, a secret-backed pod env. The
		// schema check above cannot see any of that: a sample that dropped its pullSecrets, or
		// named the wrong probe path, or wired the login password key as an inline value, is
		// still a valid Connector. So assert the SEMANTICS that make each sample usable.
		root := samplesDir()

		otpki, err := decodeConnectorSample(filepath.Join(root, "connector_otpki.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(nestedString(otpki, "spec", "image", "repository")).
			To(Equal("hub.omnitrustregistry.com/ilm-private/otpki-connector"))
		Expect(nestedString(otpki, "spec", "image", "tag")).To(Equal("1.0.0"))
		Expect(nestedStringSlice(otpki, "spec", "image", "pullSecrets")).
			To(ConsistOf("registry-credentials"), "a private image is unpullable without its secret")
		Expect(nestedString(otpki, "spec", "probes", "readiness", "path")).To(Equal("/v2/health/readiness"))
		Expect(nestedString(otpki, "spec", "probes", "startup", "path")).To(Equal("/v2/health/liveness"))
		Expect(nestedString(otpki, "spec", "registration", "platformUrl")).
			To(Equal("http://core.ilm.svc.cluster.local:8080/api"),
				"platformUrl is the platform's BASE API URL, /api included — the operator appends only /v2/connector/register")

		// The login password key travels as a POD ENV via secretKeyRef, never inline (this is
		// what closes the spec's open question about a new CRD capability: there is no gap).
		refs, found, err := unstructured.NestedSlice(otpki.Object, "spec", "secretRefs")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue(), "OT PKI must reference its Secret")
		Expect(refs).To(HaveLen(1))
		ref := refs[0].(map[string]interface{})
		Expect(ref["name"]).To(Equal("otpki-connector-secret"))
		Expect(ref["type"]).To(Equal("env"))
		keys := ref["keys"].([]interface{})
		Expect(keys).To(HaveLen(1))
		key := keys[0].(map[string]interface{})
		Expect(key["secretKey"]).To(Equal("login_password_key"))
		Expect(key["envVar"]).To(Equal("OTPKI_LOGIN_PASSWORD_KEY"))

		full, err := decodeConnectorSample(filepath.Join(root, "connector_full.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(nestedString(full, "spec", "healthCheck", "path")).To(Equal("/v1/health"),
			"the EJBCA NG connector serves its health report on the v1 interface only")

		tsf, err := decodeConnectorSample(filepath.Join(root, "connector_timestamp_formatting.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(nestedString(tsf, "spec", "image", "repository")).
			To(Equal("hub.omnitrustregistry.com/ilm-private/timestamp-formatting-connector"))
		Expect(nestedString(tsf, "spec", "image", "tag")).To(Equal("1.0.0"))
		Expect(nestedStringSlice(tsf, "spec", "image", "pullSecrets")).To(ConsistOf("registry-credentials"))
		Expect(nestedString(tsf, "spec", "probes", "readiness", "path")).To(Equal("/v2/health/readiness"))
		_, found, err = unstructured.NestedSlice(tsf.Object, "spec", "secretRefs")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse(), "this connector needs no Secret of its own")
	})

	It("the network discovery sample runs several replicas, old pods first", func() {
		// A valid Connector could still run its replicas side by side across an upgrade, or cut a
		// slice short on shutdown; assert the settings the sample exists to show.
		nd, err := decodeConnectorSample(filepath.Join(samplesDir(), "connector_network_discovery.yaml"))
		Expect(err).NotTo(HaveOccurred())

		// The YAML decoder yields float64 for every number, which NestedInt64 rejects, so read raw fields.
		replicas, found, err := unstructured.NestedFieldNoCopy(nd.Object, "spec", "replicas")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(replicas).To(BeNumerically(">", 1))

		// Only Recreate waits for every old pod to terminate; a zero-surge rolling update still overlaps them.
		Expect(nestedString(nd, "spec", "strategy", "type")).To(Equal("Recreate"))
		_, found, err = unstructured.NestedFieldNoCopy(nd.Object, "spec", "strategy", "rollingUpdate")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeFalse(), "Recreate takes no rollingUpdate block")

		grace, found, err := unstructured.NestedFieldNoCopy(nd.Object, "spec", "lifecycle", "terminationGracePeriodSeconds")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(grace).To(BeNumerically(">=", 30), "a pod must outlive the slice it is serving")

		// A node drain takes down at most one replica at a time.
		pdbEnabled, found, err := unstructured.NestedBool(nd.Object, "spec", "lifecycle", "podDisruptionBudget", "enabled")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(pdbEnabled).To(BeTrue())
		maxUnavailable, found, err := unstructured.NestedFieldNoCopy(nd.Object, "spec", "lifecycle", "podDisruptionBudget", "maxUnavailable")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(maxUnavailable).To(BeNumerically("==", 1))

		refs, found, err := unstructured.NestedSlice(nd.Object, "spec", "secretRefs")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(refs).To(HaveLen(1))
		ref := refs[0].(map[string]interface{})
		Expect(ref["type"]).To(Equal("env"))
		envBySecretKey := map[string]string{}
		for _, k := range ref["keys"].([]interface{}) {
			key := k.(map[string]interface{})
			envBySecretKey[key["secretKey"].(string)] = key["envVar"].(string)
		}
		Expect(envBySecretKey).To(Equal(map[string]string{
			"url":      "JDBC_URL",
			"username": "JDBC_USERNAME",
			"password": "JDBC_PASSWORD",
		}))

		// The root filesystem is read-only by default, and Tomcat exits at startup without a writable /tmp.
		vols, found, err := unstructured.NestedSlice(nd.Object, "spec", "volumes")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		var emptyDirMounts []string
		for _, v := range vols {
			vol := v.(map[string]interface{})
			if _, ok := vol["emptyDir"]; ok {
				emptyDirMounts = append(emptyDirMounts, vol["mountPath"].(string))
			}
		}
		Expect(emptyDirMounts).To(ContainElement("/tmp"))
	})

	It("a sample that registers through an in-cluster Core runs in Core's namespace", func() {
		// The connector's NetworkPolicy admits only its own namespace and the operator, so Core
		// reaches a connector it registered only when both share a namespace.
		inClusterCore := regexp.MustCompile(`^https?://core\.([a-z0-9-]+)\.svc[.:/]`)
		for _, path := range connectorSampleFiles() {
			obj, err := decodeConnectorSample(path)
			Expect(err).NotTo(HaveOccurred())
			url, found, err := unstructured.NestedString(obj.Object, "spec", "registration", "platformUrl")
			Expect(err).NotTo(HaveOccurred())
			match := inClusterCore.FindStringSubmatch(url)
			if !found || match == nil {
				continue
			}
			Expect(obj.GetNamespace()).To(Equal(match[1]),
				"%s registers with Core in %q, which cannot reach a connector in another namespace", path, match[1])
		}
	})
})

// samplesDir returns the absolute path of config/samples, derived from this file's own
// location so the spec is independent of the working directory.
func samplesDir() string {
	_, thisFile, _, ok := runtime.Caller(0)
	Expect(ok).To(BeTrue())
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "config", "samples")
}

// connectorSampleFiles returns the sorted absolute paths of every curated Connector
// sample under config/samples (the connector_ filename prefix).
func connectorSampleFiles() []string {
	root := samplesDir()
	matches, err := filepath.Glob(filepath.Join(root, "connector_*.yaml"))
	Expect(err).NotTo(HaveOccurred())
	sort.Strings(matches)
	return matches
}

// nestedString reads a string at a path in a decoded sample, failing the spec when it is
// absent — an absent field is exactly the regression these assertions exist to catch.
func nestedString(obj *unstructured.Unstructured, fields ...string) string {
	v, found, err := unstructured.NestedString(obj.Object, fields...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, found).To(BeTrue(), "missing field %v", fields)
	return v
}

// nestedStringSlice reads a []string at a path in a decoded sample, failing the spec when it
// is absent.
func nestedStringSlice(obj *unstructured.Unstructured, fields ...string) []string {
	v, found, err := unstructured.NestedStringSlice(obj.Object, fields...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, found).To(BeTrue(), "missing field %v", fields)
	return v
}

// decodeConnectorSample reads a sample file and decodes its YAML into an unstructured
// object, preserving exactly the fields the author wrote (so admission validates the
// real document, not a round-tripped typed struct).
func decodeConnectorSample(path string) (*unstructured.Unstructured, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // test reads a repo-local sample path
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, &obj.Object); err != nil {
		return nil, err
	}
	return obj, nil
}

// freshConnectorSampleNS creates and returns a unique namespace for one sample.
func freshConnectorSampleNS(i int) string {
	name := fmt.Sprintf("connector-sample-%d", i)
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	return name
}
