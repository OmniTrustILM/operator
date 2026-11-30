/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// quorumCMRConfig is the quorum configuration of the 2.21.0 broker: continuous membership
// reconciliation and the write-ahead log cap.
const quorumCMRConfig = "quorum_queue.continuous_membership_reconciliation.enabled = true\n" +
	"quorum_queue.continuous_membership_reconciliation.target_group_size = 3\n" +
	"raft.wal_max_size_bytes = 33554432\n"

func brokerConfig(t *testing.T, p *otilmv1alpha1.Platform) (string, bool) {
	t.Helper()
	cluster := findManagedObj(ResolveManagedMessaging(p), rmqKindCluster)
	require.NotNil(t, cluster)
	cfg, found, err := unstructured.NestedString(cluster.Object, "spec", "rabbitmq", "additionalConfig")
	require.NoError(t, err)
	return cfg, found
}

// TestQueueTypeByBundle pins that only the 2.21.0 bundle renders quorum: every Queue typed quorum
// with no delivery limit, the vhost defaulting to quorum and continuous membership reconciliation on.
func TestQueueTypeByBundle(t *testing.T) {
	t.Run("2.20.0 stays classic", func(t *testing.T) {
		p := managedMQPlatform(func(p *otilmv1alpha1.Platform) { p.Spec.Version = testVersion220 })
		objs := ResolveManagedMessaging(p)
		for _, q := range findManagedObjs(objs, rmqKindQueue) {
			_, typed, _ := unstructured.NestedString(q.Object, "spec", "type")
			assert.False(t, typed, "queue %s must not be typed", q.GetName())
			_, limited, _ := unstructured.NestedFieldNoCopy(q.Object, "spec", "arguments", "x-delivery-limit")
			assert.False(t, limited, "queue %s must not carry a delivery limit", q.GetName())
		}
		_, defaulted, _ := unstructured.NestedString(findManagedObj(objs, rmqKindVhost).Object, "spec", "defaultQueueType")
		assert.False(t, defaulted)
		_, configured := brokerConfig(t, p)
		assert.False(t, configured)
	})
	t.Run("2.21.0 is quorum", func(t *testing.T) {
		p := managedMQPlatform(func(p *otilmv1alpha1.Platform) { p.Spec.Version = testVersion221 })
		objs := ResolveManagedMessaging(p)
		queues := findManagedObjs(objs, rmqKindQueue)
		require.Len(t, queues, 12)
		for _, q := range queues {
			typ, _, _ := unstructured.NestedString(q.Object, "spec", "type")
			assert.Equal(t, "quorum", typ, q.GetName())
			limit, _, _ := unstructured.NestedFieldNoCopy(q.Object, "spec", "arguments", "x-delivery-limit")
			assert.Equal(t, int64(-1), limit, q.GetName())
		}
		def, _, _ := unstructured.NestedString(findManagedObj(objs, rmqKindVhost).Object, "spec", "defaultQueueType")
		assert.Equal(t, "quorum", def)
		cfg, _ := brokerConfig(t, p)
		assert.Equal(t, quorumCMRConfig, cfg)
	})
}

// TestRabbitmqClusterQuorumWithManagementExpose pins the order of the operator-owned config lines.
func TestRabbitmqClusterQuorumWithManagementExpose(t *testing.T) {
	p := managedMQPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Version = testVersion221
		p.Spec.Messaging.Management.Expose = true
	})
	cfg, _ := brokerConfig(t, p)
	assert.Equal(t, "management.path_prefix = "+gatewayMqPath+"\n"+quorumCMRConfig, cfg)
}

// TestQueueQuorumKeepsArguments pins that the delivery limit is merged into, not substituted for,
// a latest-only queue's retention arguments.
func TestQueueQuorumKeepsArguments(t *testing.T) {
	p := managedMQPlatform(func(p *otilmv1alpha1.Platform) { p.Spec.Version = testVersion221 })
	var found bool
	for _, q := range findManagedObjs(ResolveManagedMessaging(p), rmqKindQueue) {
		if name, _, _ := unstructured.NestedString(q.Object, "spec", "name"); name != "time-quality.config" {
			continue
		}
		found = true
		args, _, _ := unstructured.NestedMap(q.Object, "spec", "arguments")
		assert.Equal(t, map[string]interface{}{
			"x-max-length": int64(1), "x-overflow": "drop-head", "x-delivery-limit": int64(-1),
		}, args)
	}
	assert.True(t, found)
}

// TestQuorumConfigIndependentOfReplicas pins that growing the broker never changes its
// configuration, which would roll every broker pod.
func TestQuorumConfigIndependentOfReplicas(t *testing.T) {
	var configs []string
	for _, replicas := range []int32{1, 3, 5} {
		p := managedMQPlatform(func(p *otilmv1alpha1.Platform) {
			p.Spec.Version = testVersion221
			p.Spec.Messaging.Managed.Replicas = replicas
		})
		cfg, _ := brokerConfig(t, p)
		configs = append(configs, cfg)
	}
	assert.Equal(t, []string{quorumCMRConfig, quorumCMRConfig, quorumCMRConfig}, configs)
}
