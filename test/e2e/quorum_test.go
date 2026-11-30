/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo DSL
	. "github.com/onsi/gomega"    //nolint:revive // Gomega DSL

	"github.com/OmniTrustILM/operator/test/utils"
)

const (
	quorumPlatformName  = "ilm-quorum"
	quorumMQClusterName = quorumPlatformName + "-messaging"
	quorumEdgeHost      = "ilm-quorum.e2e.local"
	// quorumVhostPath is the "/" virtual host as a management API path segment.
	quorumVhostPath = "%2F"
	// quorumProxy stands in for an enrolled remote proxy: its queue and the two bindings the
	// provisioning service creates at enrollment, which no bundle declares.
	quorumProxy           = "e2e-proxy"
	quorumProxyRequestKey = "coremessage." + quorumProxy
	quorumProxyReplyKey   = "proxymessage." + quorumProxy
	quorumRetainedQueue   = "time-quality.config"
	quorumBrokerNodes     = 3
)

// quorumTopologyQueues are the 2.21.0 bundle's queues.
var quorumTopologyQueues = []string{
	"core", "core.audit-logs", "core.notifications", "core.scheduler", "core.actions", "core.validation",
	"core.events", "provider.status-poll", "provider.discovery-work", "time-quality.config",
	"time-quality.config-request", "time-quality.results",
}

// brokerQueue is the part of a management API queue representation the quorum block reads.
type brokerQueue struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	Members []string `json:"members"`
}

// brokerQueues lists the "/" virtual host's queues by name.
func brokerQueues(g Gomega, ns string) map[string]brokerQueue {
	var queues []brokerQueue
	body := brokerManagementRequest(g, ns, quorumMQClusterName, "GET", "/api/queues/"+quorumVhostPath, "")
	g.Expect(json.Unmarshal([]byte(body), &queues)).To(Succeed(), "the queue listing should parse")
	byName := make(map[string]brokerQueue, len(queues))
	for _, q := range queues {
		byName[q.Name] = q
	}
	return byName
}

// brokerQueueBindingKeys returns the routing keys a queue is bound with from an exchange.
func brokerQueueBindingKeys(g Gomega, ns, queue, exchange string) []string {
	var bindings []struct {
		Source     string `json:"source"`
		RoutingKey string `json:"routing_key"`
	}
	body := brokerManagementRequest(g, ns, quorumMQClusterName, "GET", "/api/queues/"+quorumVhostPath+"/"+queue+"/bindings", "")
	g.Expect(json.Unmarshal([]byte(body), &bindings)).To(Succeed(), "the binding listing should parse")
	var keys []string
	for _, b := range bindings {
		if b.Source == exchange {
			keys = append(keys, b.RoutingKey)
		}
	}
	return keys
}

// platformVersionMatrixQuorumSpecs registers the QUORUM-CONVERSION block of the version-matrix
// e2e: a managed 2.20.0 platform with a simulated enrolled proxy is moved to 2.21.0, and the
// broker is asserted to hold every ILM queue as quorum with the proxy's runtime bindings and a
// retained message intact; the broker is then grown to three nodes and every queue gains three
// members.
//
// Labelled "matrix-quorum" so CI runs it in its own job on its own cluster.
func platformVersionMatrixQuorumSpecs() {
	Context("Platform VERSION MATRIX — quorum conversion (managed 2.20.0 → 2.21.0, in place in vhost /)",
		Ordered, Label("managed", "matrix", "matrix-quorum"), func() {
			ns := utils.KeycloakOperatorNamespace
			var ops matrixUpstreamOperators

			BeforeAll(func() { ops = setupMatrixBlock(ns) })
			AfterAll(func() { teardownMatrixBlock(ns, quorumPlatformName, ops) })
			AfterEach(func() {
				dumpMatrixDiagnosticsOnFailure(ns, quorumPlatformName)
				dumpMigrationTopologyOnFailure(ns)
			})

			It("deploys a managed 2.20.0 Platform with classic queues and a simulated enrolled proxy", func() {
				platformYAML := fmt.Sprintf(`
apiVersion: otilm.com/v1alpha1
kind: Platform
metadata:
  name: %s
  namespace: %s
spec:
  version: "2.20.0"
  database:
    mode: managed
    managed:
      instances: 1
      version: "16"
      storage:
        size: 1Gi
  messaging:
    mode: managed
    brokerType: rabbitmq
    managed:
      replicas: 1
      version: "4.0"
      drainTimeout: "30m"
      # Small enough that three broker pods fit on one Kind node when the broker grows.
      resources:
        requests:
          cpu: 100m
          memory: 512Mi
        limits:
          memory: 1Gi
      storage:
        size: 1Gi
  keycloak:
    mode: managed
    realm: %s
    managed:
      instances: 1
      version: "%s"
  edge:
    enabled: true
    host: %s
    tls:
      source: internal
`, quorumPlatformName, ns, matrixRealm, utils.KeycloakOperatorVersion, quorumEdgeHost)
				tmpFile := writeTempYAML(platformYAML)
				defer func() { _ = os.Remove(tmpFile) }()
				_, err := utils.Run(exec.Command("kubectl", "apply", "-f", tmpFile))
				Expect(err).NotTo(HaveOccurred(), "Failed to apply the 2.20.0 managed Platform")

				By("waiting for Available=True with observedVersion 2.20.0")
				Eventually(func(g Gomega) {
					g.Expect(platformStatusField(g, ns, quorumPlatformName, "{.status.observedVersion}")).To(Equal("2.20.0"))
					g.Expect(getPlatformConditionStatusInNS(g, ns, quorumPlatformName, "Available")).To(Equal(conditionStatusTrue))
				}, 20*time.Minute, 15*time.Second).Should(Succeed())

				By("verifying every ILM queue is classic")
				Eventually(func(g Gomega) {
					queues := brokerQueues(g, ns)
					for _, name := range quorumTopologyQueues {
						g.Expect(queues).To(HaveKey(name))
						g.Expect(queues[name].Type).To(Equal("classic"), name)
					}
				}, 5*time.Minute, 10*time.Second).Should(Succeed())

				By("declaring the proxy's queue and the two bindings the provisioning service creates at enrollment")
				brokerManagementRequest(Default, ns, quorumMQClusterName, "PUT",
					"/api/queues/"+quorumVhostPath+"/"+quorumProxy, `{"durable":true,"auto_delete":false,"arguments":{}}`)
				brokerManagementRequest(Default, ns, quorumMQClusterName, "POST",
					"/api/bindings/"+quorumVhostPath+"/e/ilm-proxy/q/"+quorumProxy,
					fmt.Sprintf(`{"routing_key":%q,"arguments":{}}`, quorumProxyRequestKey))
				brokerManagementRequest(Default, ns, quorumMQClusterName, "POST",
					"/api/bindings/"+quorumVhostPath+"/e/ilm-proxy/q/core",
					fmt.Sprintf(`{"routing_key":%q,"arguments":{}}`, quorumProxyReplyKey))

				By("parking a message in the latest-only time-quality queue (exempt from the drain)")
				brokerPublish(Default, ns, quorumMQClusterName, quorumVhostPath, quorumRetainedQueue, 1)
			})

			It("converts the queues in place when spec.version moves to 2.21.0, keeping the proxy's bindings and the message", func() {
				_, err := utils.Run(exec.Command("kubectl", "patch", "platform", quorumPlatformName, "-n", ns,
					"--type=merge", "-p", `{"spec":{"version":"2.21.0"}}`))
				Expect(err).NotTo(HaveOccurred(), "Failed to patch spec.version to 2.21.0")

				phases := awaitMigrationPhases(ns, quorumPlatformName, 30*time.Minute, 10*time.Second)
				Expect(phases).To(ContainElement("CuttingOver"), "the conversion runs in the cutover")

				By("verifying the platform is Available on 2.21.0 with no migration recorded")
				Eventually(func(g Gomega) {
					g.Expect(platformStatusField(g, ns, quorumPlatformName, "{.status.observedVersion}")).To(Equal("2.21.0"))
					g.Expect(platformStatusField(g, ns, quorumPlatformName, "{.status.upgrade}")).To(BeEmpty())
					g.Expect(getPlatformConditionStatusInNS(g, ns, quorumPlatformName, "Available")).To(Equal(conditionStatusTrue))
				}, 15*time.Minute, 15*time.Second).Should(Succeed())

				By("verifying every ILM queue and the proxy's queue are quorum, and the hold is gone")
				Eventually(func(g Gomega) {
					queues := brokerQueues(g, ns)
					for _, name := range append([]string{quorumProxy}, quorumTopologyQueues...) {
						g.Expect(queues).To(HaveKey(name))
						g.Expect(queues[name].Type).To(Equal("quorum"), name)
					}
					for name := range queues {
						g.Expect(name).NotTo(HavePrefix("ilm-operator.hold."), "every hold queue is removed")
					}
				}, 5*time.Minute, 10*time.Second).Should(Succeed())

				By("verifying the proxy's runtime bindings were restored and route again")
				Eventually(func(g Gomega) {
					g.Expect(brokerQueueBindingKeys(g, ns, "core", "ilm-proxy")).To(ContainElement(quorumProxyReplyKey))
					g.Expect(brokerQueueBindingKeys(g, ns, quorumProxy, "ilm-proxy")).To(ContainElement(quorumProxyRequestKey))
					out := brokerManagementRequest(g, ns, quorumMQClusterName, "POST",
						"/api/exchanges/"+quorumVhostPath+"/ilm-proxy/publish",
						fmt.Sprintf(`{"properties":{},"routing_key":%q,"payload":"e2e","payload_encoding":"string"}`, quorumProxyRequestKey))
					g.Expect(out).To(ContainSubstring(`"routed":true`))
				}, 2*time.Minute, 10*time.Second).Should(Succeed())

				By("verifying the latest-only queue still holds the parked message itself")
				Eventually(func(g Gomega) {
					g.Expect(brokerQueueDepth(g, ns, quorumMQClusterName, quorumVhostPath, quorumRetainedQueue)).To(Equal(1))
					out := brokerManagementRequest(g, ns, quorumMQClusterName, "POST",
						"/api/queues/"+quorumVhostPath+"/"+quorumRetainedQueue+"/get",
						`{"count":1,"ackmode":"ack_requeue_true","encoding":"auto"}`)
					g.Expect(out).To(ContainSubstring(`"payload":"e2e-migration"`), "the parked message survived, not a replacement")
				}, 2*time.Minute, 10*time.Second).Should(Succeed())
			})

			It("gives every queue three members when the broker grows to three nodes", func() {
				_, err := utils.Run(exec.Command("kubectl", "patch", "platform", quorumPlatformName, "-n", ns,
					"--type=merge", "-p", fmt.Sprintf(`{"spec":{"messaging":{"managed":{"replicas":%d}}}}`, quorumBrokerNodes)))
				Expect(err).NotTo(HaveOccurred(), "Failed to grow the broker")

				Eventually(func(g Gomega) {
					g.Expect(rabbitMQClusterReadyInNS(g, quorumMQClusterName, ns)).To(BeTrue())
					queues := brokerQueues(g, ns)
					for _, name := range quorumTopologyQueues {
						g.Expect(queues[name].Members).To(HaveLen(quorumBrokerNodes), name)
					}
				}, 15*time.Minute, 15*time.Second).Should(Succeed())
			})
		})
}
