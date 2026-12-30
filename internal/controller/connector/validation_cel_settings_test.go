/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // dot import is standard Ginkgo pattern
	. "github.com/onsi/gomega"    //nolint:revive // dot import is standard Gomega pattern

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	additionalPortsField = "additionalPorts"
	serviceAccountField  = "serviceAccount"
	oneSourceRule        = "valueFrom needs exactly one of fieldRef and resourceFieldRef"
	divisorRule          = "divisor must be 1 or 1m for cpu"
)

func portEntry(name string, number int64) map[string]any {
	return map[string]any{"name": name, "port": number}
}

func envFrom(source map[string]any) []any {
	return []any{map[string]any{"name": "VALUE", "valueFrom": source}}
}

func fieldRef(path string) map[string]any {
	return map[string]any{"fieldRef": map[string]any{"fieldPath": path}}
}

func resourceFieldRef(name, divisor string) map[string]any {
	ref := map[string]any{"resource": name}
	if divisor != "" {
		ref["divisor"] = divisor
	}
	return map[string]any{"resourceFieldRef": ref}
}

var _ = Describe("Connector additionalPorts, env and serviceAccount validation", Ordered, func() {
	var ns string

	BeforeAll(func() {
		ns = createTestNamespace("test-cel-settings")
	})

	DescribeTable("refuses",
		func(name, message string, value any, field string) {
			err := createWithField(name, ns, value, field)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("the service port as an additional port", "port-service", "must not repeat the number in service.port",
			[]any{portEntry("callback", 8080)}, additionalPortsField),
		Entry("a repeated port number", "port-number", "must not repeat a port number",
			[]any{portEntry("one", 9090), portEntry("two", 9090)}, additionalPortsField),
		Entry("a repeated port name", "port-name", "Duplicate value",
			[]any{portEntry("one", 9090), portEntry("one", 9091)}, additionalPortsField),
		Entry("the port name http", "port-http", "http is the name of the port in service.port",
			[]any{portEntry("http", 9090)}, additionalPortsField),
		Entry("a port name without a letter", "port-digits", "should match", []any{portEntry("123", 9090)}, additionalPortsField),
		Entry("a port name with two hyphens in a row", "port-hyphens", "should match", []any{portEntry("a--b", 9090)}, additionalPortsField),
		Entry("a port name over 15 characters", "port-long", "may not be more than 15",
			[]any{portEntry(strings.Repeat("a", 16), 9090)}, additionalPortsField),
		Entry("port number zero", "port-zero", "greater than or equal to 1", []any{portEntry("callback", 0)}, additionalPortsField),
		Entry("a port without a number", "port-missing", "Required value", []any{map[string]any{"name": "callback"}}, additionalPortsField),
		Entry("more than 16 ports", "port-many", "must have at most 16", manyPorts(17), additionalPortsField),
		Entry("an empty peer of a port", "port-peer", ingressFromRule,
			[]any{map[string]any{"name": "callback", "port": int64(9090), "ingressFrom": []any{map[string]any{}}}}, additionalPortsField),

		Entry("value beside valueFrom", "env-both", "either value or valueFrom",
			[]any{map[string]any{"name": "VALUE", "value": "a", "valueFrom": fieldRef("status.podIP")}}, "env"),
		Entry("an empty valueFrom", "env-empty", oneSourceRule, envFrom(map[string]any{}), "env"),
		Entry("two sources", "env-two", oneSourceRule, envFrom(map[string]any{
			"fieldRef":         map[string]any{"fieldPath": "status.podIP"},
			"resourceFieldRef": map[string]any{"resource": "limits.cpu"},
		}), "env"),
		Entry("a secretKeyRef", "env-secret", "use secretRefs or configMapRefs",
			envFrom(map[string]any{"secretKeyRef": map[string]any{"name": "a", "key": "b"}}), "env"),
		Entry("an unsupported field", "env-field", "should match", envFrom(fieldRef("status.phase")), "env"),
		Entry("all labels as one value", "env-labels", "should match", envFrom(fieldRef("metadata.labels")), "env"),
		Entry("an invalid label key", "env-label-key", "should match", envFrom(fieldRef("metadata.labels['a b']")), "env"),
		Entry("a label key prefix over 253 characters", "env-label-prefix", "may not be more than 274",
			envFrom(fieldRef("metadata.labels['"+strings.Repeat("a", 254)+"/b']")), "env"),
		Entry("an annotation key prefix over 253 characters", "env-annotation-prefix", "may not be more than 274",
			envFrom(fieldRef("metadata.annotations['"+strings.Repeat("a", 254)+"/b']")), "env"),
		Entry("an unsupported resource", "env-resource", "should match", envFrom(resourceFieldRef("limits.gpu", "")), "env"),
		Entry("a memory unit for cpu", "env-divisor-cpu", divisorRule, envFrom(resourceFieldRef("limits.cpu", "1Mi")), "env"),
		Entry("a cpu unit for memory", "env-divisor-memory", divisorRule, envFrom(resourceFieldRef("limits.memory", "1m")), "env"),
		Entry("a number of units", "env-divisor-number", "Unsupported value", envFrom(resourceFieldRef("limits.memory", "1024")), "env"),

		Entry("create false without a name", "sa-no-name", "needs serviceAccount.name", map[string]any{"create": false}, serviceAccountField),
		Entry("create false with an empty name", "sa-empty-name", "needs serviceAccount.name",
			map[string]any{"create": false, "name": ""}, serviceAccountField),
		Entry("create false with annotations", "sa-annotations", "annotations has no effect",
			map[string]any{"create": false, "name": "a", "annotations": map[string]any{"b": "c"}}, serviceAccountField),
	)

	DescribeTable("accepts",
		func(name string, value any, field string) {
			Expect(createWithField(name, ns, value, field)).To(Succeed())
		},
		Entry("16 ports", "ports-max", manyPorts(16), additionalPortsField),
		Entry("a port name with digits and hyphens", "port-mixed", []any{portEntry("1-grpc-2", 9090)}, additionalPortsField),
		Entry("an env entry without a value", "env-valueless", []any{map[string]any{"name": "VALUE"}}, "env"),
		Entry("a name and annotations", "sa-create",
			map[string]any{"name": "a", "annotations": map[string]any{"b": "c"}}, serviceAccountField),
	)

	It("accepts only env sources the Deployment API accepts", func() {
		sources := []map[string]any{
			fieldRef("metadata.name"), fieldRef("metadata.namespace"), fieldRef("metadata.uid"),
			fieldRef("metadata.labels['app.kubernetes.io/name']"), fieldRef("metadata.annotations['Example.com/Contact_1']"),
			fieldRef("metadata.labels['" + strings.Repeat("a", 253) + "/b']"),
			fieldRef("spec.nodeName"), fieldRef("spec.serviceAccountName"),
			fieldRef("status.hostIP"), fieldRef("status.hostIPs"), fieldRef("status.podIP"), fieldRef("status.podIPs"),
			resourceFieldRef("limits.cpu", ""), resourceFieldRef("limits.cpu", "1m"), resourceFieldRef("requests.cpu", "1"),
			resourceFieldRef("requests.ephemeral-storage", "1G"), resourceFieldRef("limits.hugepages-2Mi", "1Mi"),
		}
		for _, unit := range []string{"0", "1", "1k", "1M", "1G", "1T", "1P", "1E", "1Ki", "1Mi", "1Gi", "1Ti", "1Pi", "1Ei"} {
			sources = append(sources, resourceFieldRef("limits.memory", unit))
		}
		env := make([]any, 0, len(sources))
		for i, source := range sources {
			env = append(env, map[string]any{"name": fmt.Sprintf("VALUE_%d", i), "valueFrom": source})
		}
		key := types.NamespacedName{Name: "env-sources", Namespace: ns}
		Expect(createWithField(key.Name, ns, env, "env")).To(Succeed())

		Eventually(func(g Gomega) {
			var dep appsv1.Deployment
			g.Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
			g.Expect(dep.Spec.Template.Spec.Containers[0].Env).To(HaveLen(len(sources)))
		}, timeout, interval).Should(Succeed())
	})
})

func manyPorts(count int64) []any {
	ports := make([]any, 0, count)
	for i := range count {
		ports = append(ports, portEntry(fmt.Sprintf("port-%d", i), 9000+i))
	}
	return ports
}
