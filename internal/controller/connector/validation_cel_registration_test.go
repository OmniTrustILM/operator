/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

var _ = Describe("Connector registration versions validation", Ordered, func() {
	var ns string

	BeforeAll(func() {
		ns = createTestNamespace("test-cel-registration")
	})

	// create submits the connector with registration.versions set as written: the Go types drop an
	// empty list.
	create := func(name string, versions ...any) error {
		conn := newConnector(name, ns)
		conn.Spec.Registration = &otilmv1alpha1.RegistrationSpec{
			PlatformURL: "http://platform.invalid/api",
			Name:        testConnectorName,
			AuthType:    otilmv1alpha1.AuthTypeNone,
		}
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(conn)
		Expect(err).NotTo(HaveOccurred())
		u := &unstructured.Unstructured{Object: object}
		u.SetGroupVersionKind(otilmv1alpha1.GroupVersion.WithKind("Connector"))
		Expect(unstructured.SetNestedSlice(u.Object, append([]any{}, versions...), "spec", "registration", "versions")).To(Succeed())
		return k8sClient.Create(ctx, u)
	}

	version := func(v, name string) any {
		entry := map[string]any{"version": v}
		if name != "" {
			entry["name"] = name
		}
		return entry
	}

	const sameName = "two versions need two different names"

	DescribeTable("refuses",
		func(name, message string, versions ...any) {
			err := create(name, versions...)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("an empty list", "empty", "spec.registration.versions"),
		Entry("a duplicate version", "duplicate", "Duplicate value", version("v1", "a"), version("v1", "b")),
		Entry("an unknown version", "unknown", "Unsupported value", version("v3", "")),
		Entry("two versions without names", "no-names", sameName, version("v1", ""), version("v2", "")),
		Entry("a name equal to the default", "default-name", sameName, version("v1", testConnectorName), version("v2", "")),
		Entry("two equal names", "equal-names", sameName, version("v1", "a"), version("v2", "a")),
		Entry("an empty name", "empty-name", "spec.registration.versions[0].name",
			map[string]any{"version": "v1", "name": ""}),
	)

	It("refuses an unknown content type of an attribute", func() {
		conn := newConnector("content-type", ns)
		conn.Spec.Registration = &otilmv1alpha1.RegistrationSpec{
			PlatformURL: "http://platform.invalid/api",
			Name:        testConnectorName,
			AuthType:    otilmv1alpha1.AuthTypeNone,
			CustomAttributes: []otilmv1alpha1.RegistrationAttribute{
				{Name: "a", Content: apiextensionsv1.JSON{Raw: []byte(`"b"`)}, ContentType: "secret"},
			},
		}
		Expect(k8sClient.Create(ctx, conn)).To(MatchError(ContainSubstring("spec.registration.customAttributes[0].contentType")))
	})

	DescribeTable("accepts",
		func(name string, versions ...any) {
			Expect(create(name, versions...)).To(Succeed())
		},
		Entry("v1 only", "v1-only", version("v1", "")),
		Entry("both, one renamed", "both-one-renamed", version("v1", "connector-v1"), version("v2", "")),
		Entry("both renamed", "both-renamed", version("v2", "a"), version("v1", "b")),
	)
})
