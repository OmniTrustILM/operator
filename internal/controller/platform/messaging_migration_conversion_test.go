/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	platformbuilder "github.com/OmniTrustILM/operator/internal/builder/platform"
	"github.com/OmniTrustILM/operator/internal/rabbitmq"
	"github.com/OmniTrustILM/operator/pkg/bom"
)

// Fixture names of the runtime topology the provisioning service creates.
const (
	proxyQueue        = "p1"
	instanceQueue     = "core-abc"
	exchangeIlmProxy  = "ilm-proxy"
	exchangeIlm       = "ilm"
	proxyResponseKey  = "proxymessage." + proxyQueue
	proxyRequestKey   = "coremessage." + proxyQueue
	instanceQueueKey  = "proxymessage.*." + instanceQueue
	coreQueue         = "core"
	queueCoreEvents   = "core.events"
	queueTimeQuality  = "time-quality.config"
	conversionPayload = "late"
)

// conversionPlatform is a managed 2.20.0 platform cutting over to 2.21.0 with a queue conversion
// recorded for every 2.21.0 queue, its gateway and scheduler fenced.
func conversionPlatform(t *testing.T) *otilmv1alpha1.Platform {
	t.Helper()
	p := migratingGatePlatform(otilmv1alpha1.MigrationPhaseCuttingOver, fencedGateway(), fencedScheduler())
	p.Spec.Version = platformVersion221
	p.Status.ObservedVersion = platformVersion220
	p.Status.Upgrade.FromVersion, p.Status.Upgrade.ToVersion = platformVersion220, platformVersion221
	var queues []string
	for _, q := range bundleFor(t, platformVersion221).Messaging.Queues {
		queues = append(queues, q.Name)
	}
	p.Status.Upgrade.QueueConversion = &otilmv1alpha1.QueueConversionStatus{Queues: queues}
	platformbuilder.DefaultImageRegistry(p)
	return p
}

// atSourceVersion is the platform rendered at the conversion's source version, 2.20.0.
func atSourceVersion(p *otilmv1alpha1.Platform) *otilmv1alpha1.Platform {
	c := p.DeepCopy()
	c.Spec.Version = platformVersion220
	return c
}

// classicBroker is the live 2.20.0 broker: every topology queue classic and bound, a remote proxy's
// queue and its two runtime bindings, one of Core's per-instance queues, and messages left behind
// in a work queue, a latest-only queue, the proxy's queue and the instance queue.
func classicBroker(t *testing.T) *memBroker {
	t.Helper()
	b := newMemBroker()
	topo := bundleFor(t, platformVersion220).Messaging
	for _, q := range topo.Queues {
		b.addQueue(q.Name, "")
	}
	for _, x := range topo.Bindings {
		b.bind(x.Source, "direct", x.Destination, x.RoutingKey)
	}
	b.addQueue(queueCoreEvents, "", "event")
	b.addQueue(queueTimeQuality, "", "tq")
	b.addQueue(proxyQueue, "", "to-proxy")
	b.addQueue(instanceQueue, "", "reply")
	b.queues[instanceQueue].args = map[string]any{"x-expires": float64(1800000)}
	b.bind(exchangeIlmProxy, "topic", coreQueue, proxyResponseKey)
	b.bind(exchangeIlmProxy, "topic", proxyQueue, proxyRequestKey)
	b.bind(exchangeIlmProxy, "topic", instanceQueue, instanceQueueKey)
	return b
}

// conversionFixture is a reconciler over the live 2.20.0 topology objects, a Core that has stopped,
// and the broker.
func conversionFixture(t *testing.T, p *otilmv1alpha1.Platform, broker rabbitmq.BrokerAdmin) *Reconciler {
	t.Helper()
	return conversionFixtureWith(t, p, broker, interceptor.Funcs{})
}

// conversionFixtureWith is conversionFixture with the client calls intercepted.
func conversionFixtureWith(t *testing.T, p *otilmv1alpha1.Platform, broker rabbitmq.BrokerAdmin, funcs interceptor.Funcs) *Reconciler {
	t.Helper()
	core := cutoverWorkload(coreDeploymentName, coreImageFor(p, platformVersion220), platformVersion220, 2, false)
	objs := []client.Object{administratorSecret(), core}
	objs = append(objs, declaredTargetTopology(atSourceVersion(p))...)
	r, _ := cutoverReconciler(t, p, funcs, objs...)
	r.BrokerAdmins = func(string, string, string) rabbitmq.BrokerAdmin { return broker }
	if b, ok := broker.(*memBroker); ok {
		r.BrokerMovers = b.mover()
	}
	return r
}

// declareTarget stands in for the gate's apply and the Topology Operator once the conversion lets
// the target through: every missing target object is created Ready, and the broker declares the
// missing topology queues quorum, with their arguments, and their bindings.
func declareTarget(t *testing.T, r *Reconciler, b *memBroker) {
	t.Helper()
	p := storedPlatform(t, r)
	for _, obj := range declaredTargetTopology(p) {
		err := r.Create(context.Background(), obj)
		if err != nil && !apierrors.IsAlreadyExists(err) {
			require.NoError(t, err)
		}
	}
	topo := bundleFor(t, platformVersion221).Messaging
	for _, q := range topo.Queues {
		if _, _, exists := b.queueState(q.Name); !exists {
			args := cloneMap(q.Arguments)
			args[queueArgType] = topo.QueueType
			require.NoError(t, b.DeclareQueue(context.Background(), "", q.Name, args))
		}
	}
	for _, x := range topo.Bindings {
		b.bind(x.Source, "direct", x.Destination, x.RoutingKey)
	}
}

// topologyOperatorRedeclares stands in for the Topology Operator reconciling a patched Queue
// object that still exists: it declares the object's queue from the object's spec, untyped
// falling back to the vhost's quorum default. A queue that already exists is left as it is.
func topologyOperatorRedeclares(b *memBroker) interceptor.Funcs {
	return interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if err := c.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		u, ok := obj.(*unstructured.Unstructured)
		if !ok || u.GetKind() != platformbuilder.ManagedMessagingQueueGVK().Kind {
			return nil
		}
		name, _, _ := unstructured.NestedString(u.Object, "spec", "name")
		typ, _, _ := unstructured.NestedString(u.Object, "spec", "type")
		if typ == "" {
			typ = bom.QueueTypeQuorum
		}
		args, _, _ := unstructured.NestedMap(u.Object, "spec", "arguments")
		if args == nil {
			args = map[string]any{}
		}
		args[queueArgType] = typ
		_ = b.DeclareQueue(ctx, "", name, args) // an existing queue of another type is refused and kept
		return nil
	}}
}

// runConversion drives the conversion pass by pass until it reports done, with during called after
// every pass. It fails the test if the conversion does not finish.
func runConversion(t *testing.T, r *Reconciler, b *memBroker, during func(*otilmv1alpha1.Platform)) *otilmv1alpha1.Platform {
	t.Helper()
	for range 30 {
		p := storedPlatform(t, r)
		done, err := r.convertQueuesInPlace(context.Background(), p)
		require.NoError(t, err)
		if done {
			return storedPlatform(t, r)
		}
		stored := storedPlatform(t, r)
		if during != nil {
			during(stored)
		}
		if stored.Status.Upgrade.QueueConversion.QueuesDeleted {
			declareTarget(t, r, b)
		}
	}
	t.Fatal("the queue conversion did not finish")
	return nil
}

// TestQueueConversionRestoresDynamicBindings: every queue comes back quorum with the bindings the
// provisioning service made, the remote proxy keeps its queue, Core's instance queue is left for
// Core to provision again, and no message is lost — including one a proxy publishes while the bare
// "core" queue is gone.
func TestQueueConversionRestoresDynamicBindings(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	// A queue outside the topology whose binding overlaps core's proxy replies.
	b.addQueue("audit-tap", "")
	b.bind(exchangeIlmProxy, "topic", "audit-tap", "proxymessage.#")
	r := conversionFixture(t, p, b)

	published := false
	got := runConversion(t, r, b, func(*otilmv1alpha1.Platform) {
		if _, _, exists := b.queueState(coreQueue); !exists && !published {
			assert.True(t, b.publish(exchangeIlmProxy, proxyResponseKey, conversionPayload), "core's hold takes it")
			published = true
		}
	})
	require.True(t, published, "the fixture must publish while core is gone")

	conv := got.Status.Upgrade.QueueConversion
	assert.True(t, conv.BindingsCaptured && conv.QueuesDeleted && conv.Restored)
	assert.ElementsMatch(t, []string{proxyQueue, instanceQueue}, dynamicNames(conv))
	assert.ElementsMatch(t, []otilmv1alpha1.PreservedBinding{
		{Source: exchangeIlmProxy, Destination: coreQueue, RoutingKey: proxyResponseKey},
		{Source: exchangeIlmProxy, Destination: proxyQueue, RoutingKey: proxyRequestKey},
		{Source: exchangeIlmProxy, Destination: instanceQueue, RoutingKey: instanceQueueKey},
	}, conv.PreservedBindings)

	for _, q := range append(conv.Queues, proxyQueue, instanceQueue) {
		typ, _, exists := b.queueState(q)
		assert.True(t, exists, q)
		assert.Equal(t, bom.QueueTypeQuorum, typ, q)
	}
	assert.True(t, b.hasProxyBinding(coreQueue, proxyResponseKey))
	assert.True(t, b.hasProxyBinding(proxyQueue, proxyRequestKey))
	assert.Equal(t, map[string]any{"x-expires": float64(1800000)}, b.queueArgs(instanceQueue),
		"a runtime queue keeps its own arguments, so its provisioner's next declaration is equivalent")

	for queue, want := range map[string][]string{
		queueCoreEvents: {"event"}, queueTimeQuality: {"tq"}, proxyQueue: {"to-proxy"}, coreQueue: {conversionPayload},
		instanceQueue: {"reply"},
	} {
		_, payloads, _ := b.queueState(queue)
		assert.Equal(t, want, payloads, queue)
	}
	for _, q := range append(conv.Queues, proxyQueue, instanceQueue) {
		_, _, holdLeft := b.queueState(holdQueueFor(q))
		assert.False(t, holdLeft, "the hold queue of %s is removed", q)
	}
	_, tapped, _ := b.queueState("audit-tap")
	assert.Equal(t, []string{conversionPayload}, tapped, "an overlapping queue keeps its own copy")
}

// TestQueueConversionResumesAfterPartialDeletion: an operator restarted mid-deletion finds a queue
// that is already quorum (its object and the broker say so) and never deletes it again.
func TestQueueConversionResumesAfterPartialDeletion(t *testing.T) {
	p := conversionPlatform(t)
	conv := p.Status.Upgrade.QueueConversion
	conv.BindingsCaptured = true
	b := classicBroker(t)
	b.addQueue(coreQueue, bom.QueueTypeQuorum, "keep")

	quorumCore := coreQueueObject(t, p)
	r := conversionFixture(t, p, b)
	require.NoError(t, r.Delete(context.Background(), coreQueueObject(t, atSourceVersion(p))))
	require.NoError(t, r.Create(context.Background(), quorumCore))

	runConversion(t, r, b, nil)

	typ, payloads, _ := b.queueState(coreQueue)
	assert.Equal(t, bom.QueueTypeQuorum, typ)
	assert.Equal(t, []string{"keep"}, payloads, "the re-declared queue was never deleted")
}

// TestQueueConversionOutrunsTopologyOperatorRedeclare: the Topology Operator re-declares a queue
// from its old Queue object whenever that object is patched, so the object is retained and gone
// before the broker queue is deleted; otherwise the queue comes back from the old spec, of the
// vhost's default type without the target's arguments, and the target's declaration is refused.
func TestQueueConversionOutrunsTopologyOperatorRedeclare(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	r := conversionFixtureWith(t, p, b, topologyOperatorRedeclares(b))

	got := runConversion(t, r, b, nil)

	for _, q := range bundleFor(t, platformVersion221).Messaging.Queues {
		typ, _, exists := b.queueState(q.Name)
		require.True(t, exists, q.Name)
		assert.Equal(t, bom.QueueTypeQuorum, typ, q.Name)
		for arg := range q.Arguments {
			assert.Contains(t, b.queueArgs(q.Name), arg, "queue %s is declared from the target's spec", q.Name)
		}
	}
	assert.True(t, got.Status.Upgrade.QueueConversion.Restored)
}

// coreQueueObject is the platform's rendered Queue object for the bare core queue, Ready.
func coreQueueObject(t *testing.T, p *otilmv1alpha1.Platform) *unstructured.Unstructured {
	t.Helper()
	for _, obj := range declaredTargetTopology(p) {
		u := obj.(*unstructured.Unstructured)
		if name, _, _ := unstructured.NestedString(u.Object, "spec", "name"); u.GetKind() == "Queue" && name == coreQueue {
			return u
		}
	}
	t.Fatal("no Queue object for core")
	return nil
}

// TestQueueConversionWaitsForFinalizers: a Queue object still held by the Topology Operator's
// finalizer is not gone, so the target topology is not declared over it.
func TestQueueConversionWaitsForFinalizers(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	held := coreQueueObject(t, atSourceVersion(p))
	held.SetFinalizers([]string{"deletion.finalizers.queues.rabbitmq.com"})
	r := conversionFixture(t, p, b)
	require.NoError(t, r.Delete(context.Background(), held.DeepCopy()))
	require.NoError(t, r.Create(context.Background(), held))

	for range 5 {
		done, err := r.convertQueuesInPlace(context.Background(), storedPlatform(t, r))
		require.NoError(t, err)
		require.False(t, done)
	}
	assert.False(t, storedPlatform(t, r).Status.Upgrade.QueueConversion.QueuesDeleted,
		"a queue behind its finalizer still exists")

	var live unstructured.Unstructured
	live.SetGroupVersionKind(held.GroupVersionKind())
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(held), &live))
	live.SetFinalizers(nil)
	require.NoError(t, r.Update(context.Background(), &live))

	runConversion(t, r, b, nil)
}

// TestQueueConversionSkipsMatchingQueues: a remote proxy's queue that is already quorum is neither
// recorded nor touched.
func TestQueueConversionSkipsMatchingQueues(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	b.addQueue("p2", bom.QueueTypeQuorum, "pending")
	b.bind(exchangeIlmProxy, "topic", "p2", "coremessage.p2")
	r := conversionFixture(t, p, b)

	got := runConversion(t, r, b, nil)

	assert.ElementsMatch(t, []string{proxyQueue, instanceQueue}, dynamicNames(got.Status.Upgrade.QueueConversion))
	_, payloads, _ := b.queueState("p2")
	assert.Equal(t, []string{"pending"}, payloads)
}

// TestQueueConversionWaitsForCore: nothing is captured or deleted while Core still runs pods.
func TestQueueConversionWaitsForCore(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	r := conversionFixture(t, p, b)
	var core appsv1.Deployment
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: coreDeploymentName, Namespace: migrationTestNS}, &core))
	core.Status.Replicas = 2
	require.NoError(t, r.Status().Update(context.Background(), &core))

	done, err := r.convertQueuesInPlace(context.Background(), storedPlatform(t, r))
	require.NoError(t, err)
	assert.False(t, done)

	got := storedPlatform(t, r)
	w, fenced := fencedWorkloadFor(got, coreDeploymentName)
	assert.True(t, fenced, "Core is fenced")
	assert.Equal(t, int32(2), w.Replicas, "at the count it is restored to")
	assert.False(t, got.Status.Upgrade.QueueConversion.BindingsCaptured)
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: coreDeploymentName, Namespace: migrationTestNS}, &core))
	assert.Equal(t, int32(0), *core.Spec.Replicas)
}

// TestQueueConversionKeepsGatewayFenced: while the conversion runs, the cutover holds Core's
// workload back and the gateway stays fenced.
func TestQueueConversionKeepsGatewayFenced(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	b.failDeclare = true
	r := conversionFixture(t, p, b)

	for range 4 {
		render, handled, _, err := r.migrationCuttingOverPhase(context.Background(), storedPlatform(t, r),
			migrationRender{version: platformVersion221, bundle: bundleFor(t, platformVersion221)})
		require.NoError(t, err)
		require.False(t, handled)
		assert.True(t, render.holdCore)
	}
	got := storedPlatform(t, r)
	_, gatewayFenced := fencedWorkloadFor(got, gatewayWorkloadName)
	assert.True(t, gatewayFenced)
	assert.Contains(t, migrationConditionMessage(got), "converting the queues in place; waiting")
}

func migrationConditionMessage(p *otilmv1alpha1.Platform) string {
	for _, c := range p.Status.Conditions {
		if c.Type == conditionMessagingMigration {
			return c.Message
		}
	}
	return ""
}

// TestQueueConversionWithholdsQuorumTopologyUntilDeleted: until the queues to convert are gone the
// render applies neither their Queue and Binding objects nor the Vhost.
func TestQueueConversionWithholdsQuorumTopologyUntilDeleted(t *testing.T) {
	p := conversionPlatform(t)
	held := conversionWithheld(p)
	kinds := map[string]int{}
	for _, obj := range withoutWithheld(platformbuilder.ResolveManagedMessaging(p), nil) {
		if _, withheld := held[managedObjectIdentity(obj)]; withheld {
			kinds[obj.GetObjectKind().GroupVersionKind().Kind]++
		}
	}
	assert.Equal(t, map[string]int{"Queue": 12, "Binding": 11, "Vhost": 1, "RabbitmqCluster": 1}, kinds)
	assert.Len(t, withoutWithheld(platformbuilder.ResolveManagedMessaging(p), held),
		len(platformbuilder.ResolveManagedMessaging(p))-25)

	p.Status.Upgrade.QueueConversion.QueuesDeleted = true
	assert.Len(t, conversionWithheld(p), 1, "the broker restarts only once the held messages are back")
	p.Status.Upgrade.QueueConversion.Restored = true
	assert.Empty(t, conversionWithheld(p))
	p.Status.Upgrade.QueueConversion = nil
	assert.Empty(t, conversionWithheld(p))
}

// TestPreservedBindingArgumentsRoundTrip: binding arguments survive the status record.
func TestPreservedBindingArgumentsRoundTrip(t *testing.T) {
	b := rabbitmq.Binding{Source: exchangeIlmProxy, Destination: coreQueue, RoutingKey: "k", Arguments: map[string]any{"x-match": "all"}}
	pb, err := preservedBinding(b)
	require.NoError(t, err)
	back, err := brokerBinding(pb)
	require.NoError(t, err)
	assert.Equal(t, b, back)

	_, err = brokerBinding(otilmv1alpha1.PreservedBinding{Destination: coreQueue, Arguments: nil})
	assert.NoError(t, err)
}

// TestQueueConversionStartsFromLiveQueueObjects: a develop platform already on 2.21.0 whose Queue
// objects are still classic starts a migration that records the conversion, from and to the same
// version.
func TestQueueConversionStartsFromLiveQueueObjects(t *testing.T) {
	p := migrationGatePlatform()
	p.Spec.Version, p.Status.ObservedVersion = platformVersion221, platformVersion221
	objs := append(producerWorkloads(1, 1), declaredTargetTopology(atSourceVersion(p))...)
	r, _ := cutoverReconciler(t, p, interceptor.Funcs{}, objs...)

	_, _, _, err := r.gateMessagingMigration(context.Background(), storedPlatform(t, r),
		bundleFor(t, platformVersion221), platformVersion221)
	require.NoError(t, err)

	u := storedPlatform(t, r).Status.Upgrade
	require.NotNil(t, u)
	assert.Equal(t, platformVersion221, u.FromVersion)
	assert.Equal(t, platformVersion221, u.ToVersion)
	require.NotNil(t, u.QueueConversion)
	assert.Len(t, u.QueueConversion.Queues, 12)
}

// TestQueueConversionRefusedWhenCRDPrunesIt: a Platform CRD older than the operator drops
// status.upgrade.queueConversion, so the migration is not started and the platform reports the
// outdated CRD instead of cutting over without converting.
func TestQueueConversionRefusedWhenCRDPrunesIt(t *testing.T) {
	p := migrationGatePlatform()
	p.Spec.Version, p.Status.ObservedVersion = platformVersion221, platformVersion221
	objs := append(producerWorkloads(1, 1), declaredTargetTopology(atSourceVersion(p))...)
	pruneConversion := interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if pl, ok := obj.(*otilmv1alpha1.Platform); ok && pl.Status.Upgrade != nil {
				pl.Status.Upgrade.QueueConversion = nil
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	r, _ := cutoverReconciler(t, p, pruneConversion, objs...)

	_, handled, res, err := r.gateMessagingMigration(context.Background(), storedPlatform(t, r),
		bundleFor(t, platformVersion221), platformVersion221)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, migrationCRDOutdatedRequeue, res.RequeueAfter)

	stored := storedPlatform(t, r)
	assert.Nil(t, stored.Status.Upgrade)
	assert.Equal(t, otilmv1alpha1.PlatformPhaseDegraded, stored.Status.Phase)
	c := meta.FindStatusCondition(stored.Status.Conditions, conditionMessagingMigration)
	require.NotNil(t, c)
	assert.Equal(t, reasonMigrationCRDOutdated, c.Reason)
	assert.Contains(t, c.Message, "status.upgrade.queueConversion")

	var gateway appsv1.Deployment
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Namespace: migrationTestNS, Name: gatewayWorkloadName}, &gateway))
	assert.Equal(t, int32(1), *gateway.Spec.Replicas, "nothing is fenced")
}

// TestQueueConversionNotStartedWhenProbeFails: a dry-run status write that fails records nothing and
// leaves the producers running.
func TestQueueConversionNotStartedWhenProbeFails(t *testing.T) {
	p := migrationGatePlatform()
	p.Spec.Version, p.Status.ObservedVersion = platformVersion221, platformVersion221
	objs := append(producerWorkloads(1, 1), declaredTargetTopology(atSourceVersion(p))...)
	failProbe := interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			o := &client.SubResourceUpdateOptions{}
			o.ApplyOptions(opts)
			if len(o.DryRun) > 0 {
				return apierrors.NewServiceUnavailable("probe")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}
	r, _ := cutoverReconciler(t, p, failProbe, objs...)

	_, handled, _, err := r.gateMessagingMigration(context.Background(), storedPlatform(t, r),
		bundleFor(t, platformVersion221), platformVersion221)
	assert.Error(t, err)
	assert.True(t, handled)
	assert.Nil(t, storedPlatform(t, r).Status.Upgrade)
}

// TestQueueConversionNotStartedOnQuorumObjects: once the Queue objects are quorum the same
// platform reconciles normally.
func TestQueueConversionNotStartedOnQuorumObjects(t *testing.T) {
	p := migrationGatePlatform()
	p.Spec.Version, p.Status.ObservedVersion = platformVersion221, platformVersion221
	objs := append(producerWorkloads(1, 1), declaredTargetTopology(p)...)
	r, _ := cutoverReconciler(t, p, interceptor.Funcs{}, objs...)

	_, handled, _, err := r.gateMessagingMigration(context.Background(), storedPlatform(t, r),
		bundleFor(t, platformVersion221), platformVersion221)
	require.NoError(t, err)
	assert.False(t, handled)
	assert.Nil(t, storedPlatform(t, r).Status.Upgrade)
}

// TestQueueConversionReleasesCoreAtCoreStage: after the conversion the cutover releases the Core
// it stopped, at its Core stage, once the target template is on it.
func TestQueueConversionReleasesCoreAtCoreStage(t *testing.T) {
	p := conversionPlatform(t)
	p.Status.Upgrade.Fenced = []otilmv1alpha1.FencedWorkload{
		fencedGateway(), {Name: coreDeploymentName, Kind: kindDeployment, Replicas: 2},
	}
	conv := p.Status.Upgrade.QueueConversion
	conv.BindingsCaptured, conv.QueuesDeleted, conv.Restored = true, true, true
	scheduler := cutoverWorkload(schedulerWorkloadName, schedulerImageFor(p, platformVersion221), platformVersion221, 1, true)
	core := cutoverWorkload(coreDeploymentName, coreImageFor(p, platformVersion221), platformVersion221, 0, true)
	objs := append([]client.Object{scheduler, core}, declaredTargetTopology(p)...)
	r, _ := cutoverReconciler(t, p, interceptor.Funcs{}, objs...)

	render, handled, _, err := r.migrationCuttingOverPhase(context.Background(), storedPlatform(t, r),
		migrationRender{version: platformVersion221, bundle: bundleFor(t, platformVersion221)})
	require.NoError(t, err)
	require.False(t, handled)
	assert.False(t, render.holdCore, "Core's target template is applied at its stage")

	_, fenced := fencedWorkloadFor(storedPlatform(t, r), coreDeploymentName)
	assert.False(t, fenced)
	var live appsv1.Deployment
	require.NoError(t, r.Get(context.Background(), client.ObjectKey{Name: coreDeploymentName, Namespace: migrationTestNS}, &live))
	assert.Equal(t, int32(2), *live.Spec.Replicas)
}

func dynamicNames(conv *otilmv1alpha1.QueueConversionStatus) []string {
	var names []string
	for _, d := range conv.DynamicQueues {
		names = append(names, d.Name)
	}
	return names
}

// TestQueueConversionLetsAttachedConsumerDrain: a queue a connected proxy consumes is unbound and
// left to the proxy to drain; the conversion never takes messages from under a consumer, and
// deletes the queue only once nothing is ready or unacknowledged.
func TestQueueConversionLetsAttachedConsumerDrain(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	b.attach(proxyQueue, 1, 1)
	r := conversionFixture(t, p, b)

	for range 6 {
		_, err := r.convertQueuesInPlace(context.Background(), storedPlatform(t, r))
		require.NoError(t, err)
	}
	_, payloads, exists := b.queueState(proxyQueue)
	require.True(t, exists, "kept while its consumer still holds a delivery")
	assert.Equal(t, []string{"to-proxy"}, payloads, "never moved from under a consumer")
	assert.False(t, b.hasProxyBinding(proxyQueue, proxyRequestKey), "unbound, so nothing new arrives")
	assert.False(t, storedPlatform(t, r).Status.Upgrade.QueueConversion.QueuesDeleted)

	b.consume(proxyQueue)
	runConversion(t, r, b, nil)
	typ, _, _ := b.queueState(proxyQueue)
	assert.Equal(t, bom.QueueTypeQuorum, typ)
	assert.True(t, b.hasProxyBinding(proxyQueue, proxyRequestKey))
}

// TestQueueConversionRetainsStaleQueueObject: a Queue object still saying classic over a queue the
// broker already reports quorum is removed without its finalizer deleting that queue.
func TestQueueConversionRetainsStaleQueueObject(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	b.addQueue(coreQueue, bom.QueueTypeQuorum, "keep")
	var patched []string
	funcs := interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
		if data, err := patch.Data(obj); err == nil && strings.Contains(string(data), `"deletionPolicy":"retain"`) {
			patched = append(patched, obj.GetName())
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	core := cutoverWorkload(coreDeploymentName, coreImageFor(p, platformVersion220), platformVersion220, 2, false)
	objs := append([]client.Object{administratorSecret(), core}, declaredTargetTopology(atSourceVersion(p))...)
	r, _ := cutoverReconciler(t, p, funcs, objs...)
	r.BrokerAdmins = func(string, string, string) rabbitmq.BrokerAdmin { return b }
	r.BrokerMovers = b.mover()

	runConversion(t, r, b, nil)

	_, payloads, _ := b.queueState(coreQueue)
	assert.Equal(t, []string{"keep"}, payloads)
	assert.Contains(t, patched, coreQueueObject(t, atSourceVersion(p)).GetName(),
		"the classic Queue object is set to retain before it is deleted")
}

// TestQueueConversionResumesAfterHoldDeleted: an operator that stopped after deleting the hold but
// before recording it finishes the restore instead of failing on the missing queue.
func TestQueueConversionResumesAfterHoldDeleted(t *testing.T) {
	p := conversionPlatform(t)
	b := classicBroker(t)
	r := conversionFixture(t, p, b)
	runConversion(t, r, b, nil)

	stored := storedPlatform(t, r)
	stored.Status.Upgrade.QueueConversion.Restored = false
	require.NoError(t, r.Status().Update(context.Background(), stored))
	done, err := r.convertQueuesInPlace(context.Background(), storedPlatform(t, r))
	require.NoError(t, err)
	assert.True(t, done)
}

// TestDynamicQueuesUnderHostnameRoutingKey: with the per-instance routing key overridden to the
// bare hostname, an enrolled proxy's queue is still converted, and a queue bound from the proxy
// exchange that is neither a proxy's nor an instance's is left alone.
func TestDynamicQueuesUnderHostnameRoutingKey(t *testing.T) {
	p := conversionPlatform(t)
	p.Spec.Provisioning = &otilmv1alpha1.ProvisioningSpec{Mode: "deploy",
		Deploy: &otilmv1alpha1.ProvisioningDeploySpec{BootstrapSecretRef: provisioningBootstrapSecret, RoutingKey: "${HOSTNAME}"}}
	b := classicBroker(t)
	b.addQueue("audit-tap", "", "x")
	b.bind(exchangeIlmProxy, "topic", "audit-tap", "proxymessage.#")
	r := conversionFixture(t, p, b)

	got := runConversion(t, r, b, nil)

	assert.Contains(t, dynamicNames(got.Status.Upgrade.QueueConversion), proxyQueue)
	assert.NotContains(t, dynamicNames(got.Status.Upgrade.QueueConversion), "audit-tap")
	typ, _, exists := b.queueState("audit-tap")
	assert.True(t, exists)
	assert.Equal(t, "", typ, "an unknown queue is left as it is")
}

// TestConversionAcrossRenameNamesTheSteppingStone: a pinned 2.18.0 platform asked for 2.21.0 is
// sent through the newest classic version on the target's exchanges.
func TestConversionAcrossRenameNamesTheSteppingStone(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion218, platformVersion221)
	got := conversionAcrossRenameRefusal(p, bundleFor(t, platformVersion221), platformVersion221)
	assert.Equal(t, migrationActionRefuse, got.Action)
	assert.Equal(t, reasonSteppingStoneRequired, got.Reason)
	assert.Contains(t, got.Message, "upgrade to "+platformVersion220+" first")
}

// TestDynamicQueuesOnConfiguredProvisioningExchange: Core's per-instance queues bound on an
// exchange the provisioning service is configured with are converted too.
func TestDynamicQueuesOnConfiguredProvisioningExchange(t *testing.T) {
	p := conversionPlatform(t)
	p.Spec.Provisioning = &otilmv1alpha1.ProvisioningSpec{Mode: "deploy",
		Deploy: &otilmv1alpha1.ProvisioningDeploySpec{BootstrapSecretRef: provisioningBootstrapSecret, Exchange: "custom-proxy"}}
	b := classicBroker(t)
	b.addQueue("core-0", "")
	b.bind("custom-proxy", "topic", "core-0", "proxymessage.*.core-0")
	r := conversionFixture(t, p, b)

	got := runConversion(t, r, b, nil)

	assert.Contains(t, dynamicNames(got.Status.Upgrade.QueueConversion), "core-0")
	typ, _, _ := b.queueState("core-0")
	assert.Equal(t, bom.QueueTypeQuorum, typ)
}
