/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

const (
	ingressFromRule = "either an ipBlock alone, or a namespaceSelector and/or podSelector"
	testCIDR        = "10.0.0.0/8"
)

var _ = Describe("Connector probe, securityContext and ingressFrom validation", Ordered, func() {
	var ns string

	BeforeAll(func() {
		ns = createTestNamespace("test-cel-workload")
	})

	// create submits the connector with one spec field set as written: the Go types drop a zero.
	create := func(name string, value any, path ...string) error {
		conn := newConnector(name, ns)
		object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(conn)
		Expect(err).NotTo(HaveOccurred())
		u := &unstructured.Unstructured{Object: object}
		u.SetGroupVersionKind(otilmv1alpha1.GroupVersion.WithKind("Connector"))
		Expect(unstructured.SetNestedField(u.Object, value, append([]string{"spec"}, path...)...)).To(Succeed())
		return k8sClient.Create(ctx, u)
	}

	DescribeTable("refuses",
		func(name, message string, value any, path ...string) {
			err := create(name, value, path...)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("a zero probe timeout", "timeout-zero", "timeoutSeconds", int64(0), "probes", "liveness", "timeoutSeconds"),
		Entry("a negative probe timeout", "timeout-negative", "timeoutSeconds", int64(-1), "probes", "readiness", "timeoutSeconds"),
		Entry("the root uid", "uid-zero", "runAsUser", int64(0), "securityContext", "runAsUser"),
		Entry("a negative gid", "gid-negative", "runAsGroup", int64(-1), "securityContext", "runAsGroup"),
		Entry("an empty peer", "peer-empty", ingressFromRule,
			[]any{map[string]any{}}, "networkPolicy", "ingressFrom"),
		Entry("an ipBlock combined with a namespaceSelector", "peer-block-namespace", ingressFromRule,
			[]any{map[string]any{"ipBlock": map[string]any{"cidr": testCIDR}, "namespaceSelector": map[string]any{}}},
			"networkPolicy", "ingressFrom"),
		Entry("an ipBlock combined with a podSelector", "peer-block-pod", ingressFromRule,
			[]any{map[string]any{"ipBlock": map[string]any{"cidr": testCIDR}, "podSelector": map[string]any{}}},
			"networkPolicy", "ingressFrom"),
	)

	DescribeTable("accepts",
		func(name string, value any, path ...string) {
			Expect(create(name, value, path...)).To(Succeed())
		},
		Entry("the root group", "gid-zero", int64(0), "securityContext", "runAsGroup"),
		Entry("a peer selecting every namespace", "peer-namespaces",
			[]any{map[string]any{"namespaceSelector": map[string]any{}}}, "networkPolicy", "ingressFrom"),
		Entry("a peer with only an ipBlock", "peer-block",
			[]any{map[string]any{"ipBlock": map[string]any{"cidr": testCIDR}}}, "networkPolicy", "ingressFrom"),
		Entry("a peer selecting pods of other namespaces", "peer-both-selectors",
			[]any{map[string]any{"namespaceSelector": map[string]any{}, "podSelector": map[string]any{}}},
			"networkPolicy", "ingressFrom"),
	)
})
