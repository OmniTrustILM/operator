/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

// messaging_migration_conversion.go is the IN-PLACE QUEUE CONVERSION of the messaging-migration
// engine: a move between bundles that keeps the virtual host and every topology object name but
// declares the queues with another type (2.21.0 made them quorum). The Messaging Topology Operator
// refuses to change a Queue's type or arguments, so each queue is deleted and declared again, inside
// the ordinary fenced, drained migration, during the cutover.
//
// SECURITY: queue, exchange and routing-key names go to status; nothing here writes a virtual host,
// a host or a credential to a condition, an Event or a log.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	platformbuilder "github.com/OmniTrustILM/operator/internal/builder/platform"
	"github.com/OmniTrustILM/operator/internal/rabbitmq"
	"github.com/OmniTrustILM/operator/pkg/bom"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// queueConversionInFlight reports whether the recorded migration converts queues in place.
func queueConversionInFlight(p *otilmv1alpha1.Platform) bool {
	return p.Status.Upgrade != nil && p.Status.Upgrade.QueueConversion != nil
}

// liveQueueTypes reads the type every live Queue object of the platform's broker declares in the
// target's virtual host, keyed by queue name. It reads only when the answer can matter: a managed
// broker, no migration already recorded, and a target bundle that declares a queue type.
func (r *Reconciler) liveQueueTypes(ctx context.Context, p *otilmv1alpha1.Platform, target bom.Bundle) (liveQueueTypes, error) {
	if !platformbuilder.MessagingManaged(p) || migrationInFlight(p) || target.Messaging.QueueType == "" {
		return nil, nil
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(platformbuilder.ManagedMessagingQueueGVK().GroupVersion().WithKind("QueueList"))
	if err := r.List(ctx, &list, client.InNamespace(p.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, safeErrorf(err, "listing the messaging topology's queues to compare their type failed (%s)",
			apiFailureReason(err))
	}
	vhost := platformbuilder.ManagedVirtualHostFor(p, target)
	cluster := platformbuilder.ManagedMessagingName(p)
	live := liveQueueTypes{}
	for _, q := range list.Items {
		name, _, _ := unstructured.NestedString(q.Object, "spec", "name")
		qvhost, _, _ := unstructured.NestedString(q.Object, "spec", "vhost")
		ref, _, _ := unstructured.NestedString(q.Object, "spec", "rabbitmqClusterReference", "name")
		if name == "" || qvhost != vhost || ref != cluster {
			continue
		}
		typ, _, _ := unstructured.NestedString(q.Object, "spec", "type")
		if typ == "classic" {
			typ = ""
		}
		live[name] = typ
	}
	return live, nil
}

// Names of the temporary objects that hold messages while queues are re-declared. The alternate
// exchange policy routes anything the platform's exchanges cannot route (a remote proxy publishing
// to a queue that is momentarily gone) into the hold queue, which is classic so it can be deleted
// only while empty.
const (
	conversionHoldName   = "ilm-operator.conversion-hold"
	conversionPolicyName = "ilm-operator-conversion-hold"
	// conversionPolicyPriority outranks a policy a user may have put on the same exchanges.
	conversionPolicyPriority = 100
	// Headers marking a message the conversion moved out of a queue into the hold: the queue it
	// returns to, and the conversion's token, without which the queue header is not trusted.
	headerHeldQueue = "x-otilm-held-queue"
	headerHeldToken = "x-otilm-held-token" //nolint:gosec // G101: a header name, not a credential
	// conversionMovesPerPass bounds the messages one reconcile moves, so a long queue spreads its
	// move across passes instead of holding a reconcile open.
	conversionMovesPerPass = 200
)

// Queue argument names and values the conversion declares.
const (
	queueArgType          = "x-queue-type"
	queueArgDeliveryLimit = "x-delivery-limit"
	queueTypeClassic      = "classic"
)

// conversionTarget is what the conversion needs to talk to the broker: the client, the vhost, the
// target bundle's topology and the queue type it declares.
type conversionTarget struct {
	admin rabbitmq.BrokerAdmin
	vhost string
	topo  bom.MessagingTopology
}

// convertQueuesInPlace runs the conversion's next step and reports whether it is complete. Each
// step is measured from the broker and the cluster, and every decision that a restart could not
// re-derive is persisted before the step it authorises. It runs only during CuttingOver, after
// the drain, with the producers fenced.
func (r *Reconciler) convertQueuesInPlace(ctx context.Context, p *otilmv1alpha1.Platform) (bool, error) {
	conv := p.Status.Upgrade.QueueConversion
	if conv.Restored {
		return true, nil
	}
	if !conv.QueuesDeleted {
		stopped, err := r.stopCoreForConversion(ctx, p)
		if err != nil || !stopped {
			return false, err
		}
	}
	t, err := r.conversionTarget(ctx, p)
	if err != nil {
		return false, err
	}
	if !conv.BindingsCaptured {
		if err := r.captureConversionBindings(ctx, p, t); err != nil {
			return false, err
		}
	}
	if !conv.QueuesDeleted {
		return false, r.deleteQueuesToConvert(ctx, p, t)
	}
	declared, err := r.targetTopologyDeclared(ctx, p)
	if err != nil || !declared {
		return false, err
	}
	return r.restoreAfterConversion(ctx, p, t)
}

// conversionTarget builds the broker client for the conversion. The vhost and the topology are the
// target bundle's: source and target share the vhost, and the target is what is being declared.
func (r *Reconciler) conversionTarget(ctx context.Context, p *otilmv1alpha1.Platform) (conversionTarget, error) {
	target, ok := bom.BundleFor(p.Status.Upgrade.ToVersion)
	if !ok {
		return conversionTarget{}, fmt.Errorf("the queue conversion targets platform version %q, which this operator build does not carry",
			p.Status.Upgrade.ToVersion)
	}
	admin, err := r.sourceBrokerAdmin(ctx, p)
	if err != nil {
		return conversionTarget{}, err
	}
	return conversionTarget{admin: admin, vhost: platformbuilder.ManagedVirtualHostFor(p, target), topo: target.Messaging}, nil
}

// stopCoreForConversion fences Core and reports whether its pods are gone. Core is the drain's
// consumer, so it runs through Fencing and Draining; the conversion stops it afterwards because it
// publishes and consumes on the queues about to be deleted. The cutover releases it at its Core
// stage.
func (r *Reconciler) stopCoreForConversion(ctx context.Context, p *otilmv1alpha1.Platform) (bool, error) {
	if err := r.recordCoreFence(ctx, p); err != nil {
		return false, err
	}
	if err := r.enforceMigrationFence(ctx, p); err != nil {
		return false, err
	}
	w, _ := fencedWorkloadFor(p, coreDeploymentName)
	obj, err := workloadObject(w.Kind)
	if err != nil {
		return false, err
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: coreDeploymentName}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("reading %s %q to check it stopped: %w", w.Kind, coreDeploymentName, err)
	}
	return workloadObservedReplicas(obj) == 0, nil
}

// recordCoreFence adds Core to the fence's record, at the replica count it is restored to, unless
// it is already there.
func (r *Reconciler) recordCoreFence(ctx context.Context, p *otilmv1alpha1.Platform) error {
	if _, fenced := fencedWorkloadFor(p, coreDeploymentName); fenced {
		return nil
	}
	kind := string(otilmv1alpha1.WorkloadKindDeployment)
	if p.Spec.Core.WorkloadType == otilmv1alpha1.WorkloadKindStatefulSet {
		kind = string(otilmv1alpha1.WorkloadKindStatefulSet)
	}
	obj, err := workloadObject(kind)
	if err != nil {
		return err
	}
	entry := otilmv1alpha1.FencedWorkload{Name: coreDeploymentName, Kind: kind}
	if err := r.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: coreDeploymentName}, obj); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("reading %s %q to stop it for the queue conversion: %w", kind, coreDeploymentName, err)
		}
		entry.Absent = true
	} else {
		entry.Replicas = workloadReplicaCount(obj)
	}
	u := p.Status.Upgrade
	u.Fenced = append(u.Fenced, entry)
	if err := r.writeStatus(ctx, p); err != nil {
		u.Fenced = u.Fenced[:len(u.Fenced)-1]
		return err
	}
	return nil
}

// captureConversionBindings records, once and before anything is deleted, every binding on the
// queues to convert that the topology does not declare, the runtime queues converted with them,
// and the token that marks the messages the conversion moves into the hold.
func (r *Reconciler) captureConversionBindings(ctx context.Context, p *otilmv1alpha1.Platform, t conversionTarget) error {
	conv := p.Status.Upgrade.QueueConversion
	states, err := t.admin.Queues(ctx, t.vhost)
	if err != nil {
		return err
	}
	byName := queuesByName(states)
	dynamic, err := r.dynamicQueues(ctx, p, t, byName)
	if err != nil {
		return err
	}
	var converted []otilmv1alpha1.ConvertedQueue
	names := slices.Clone(conv.Queues)
	for _, d := range dynamic {
		cq, err := convertedQueue(d)
		if err != nil {
			return err
		}
		converted = append(converted, cq)
		names = append(names, d.Name)
	}
	preserved, err := runtimeBindings(ctx, t, names, byName)
	if err != nil {
		return err
	}
	token, err := randomToken()
	if err != nil {
		return err
	}
	previous := *conv
	conv.DynamicQueues, conv.PreservedBindings, conv.HoldToken, conv.BindingsCaptured = converted, preserved, token, true
	if err := r.writeStatus(ctx, p); err != nil {
		*conv = previous
		return err
	}
	log.FromContext(ctx).Info("messaging queue conversion: captured the bindings created at runtime",
		"bindings", len(preserved), "runtimeQueues", len(converted))
	return nil
}

// runtimeBindings lists the bindings on the named classic queues that the topology does not
// declare, the default exchange's excluded.
func runtimeBindings(ctx context.Context, t conversionTarget, names []string, byName map[string]rabbitmq.QueueState) ([]otilmv1alpha1.PreservedBinding, error) {
	declared := declaredBindings(t.topo)
	var preserved []otilmv1alpha1.PreservedBinding
	for _, q := range names {
		if s, exists := byName[q]; !exists || queueType(s) == t.topo.QueueType {
			continue
		}
		bindings, err := t.admin.QueueBindings(ctx, t.vhost, q)
		if err != nil {
			return nil, err
		}
		for _, b := range bindings {
			if b.Source == "" || declared[bindingKey(b.Source, b.Destination, b.RoutingKey)] {
				continue
			}
			pb, err := preservedBinding(b)
			if err != nil {
				return nil, err
			}
			preserved = append(preserved, pb)
		}
	}
	return preserved, nil
}

// dynamicQueues finds the classic queues created at runtime that the conversion re-declares: a
// queue the topology does not declare and that is bound from the proxy exchange either with the
// routing key Core's per-instance queue is provisioned with, or with a key ending in ".<queue>",
// as the provisioning service binds an enrolled proxy's queue. Any other queue is left alone.
func (r *Reconciler) dynamicQueues(ctx context.Context, p *otilmv1alpha1.Platform, t conversionTarget, byName map[string]rabbitmq.QueueState) ([]rabbitmq.QueueState, error) {
	declared := make(map[string]struct{}, len(t.topo.Queues))
	for _, q := range t.topo.Queues {
		declared[q.Name] = struct{}{}
	}
	proxyExchanges := map[string]bool{}
	for _, e := range t.topo.Exchanges {
		proxyExchanges[e.Name] = e.Type == bom.ExchangeTypeTopic
	}
	bound, err := boundProxyQueues(ctx, t.admin, bom.Bundle{Messaging: t.topo}, t.vhost)
	if err != nil {
		return nil, err
	}
	var dynamic []rabbitmq.QueueState
	for _, q := range bound {
		s, exists := byName[q]
		if _, ok := declared[q]; ok || !exists || queueType(s) == t.topo.QueueType {
			continue
		}
		bindings, err := t.admin.QueueBindings(ctx, t.vhost, q)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(bindings, func(b rabbitmq.Binding) bool {
			return proxyExchanges[b.Source] &&
				(b.RoutingKey == platformbuilder.InstanceQueueRoutingKey(p, q) || strings.HasSuffix(b.RoutingKey, "."+q))
		}) {
			dynamic = append(dynamic, s)
		}
	}
	return dynamic, nil
}

// deleteQueuesToConvert installs the hold, empties and deletes every queue to convert, and records
// once everything is gone. A queue already of the target type is never deleted.
func (r *Reconciler) deleteQueuesToConvert(ctx context.Context, p *otilmv1alpha1.Platform, t conversionTarget) error {
	conv := p.Status.Upgrade.QueueConversion
	if err := installConversionHold(ctx, t); err != nil {
		return err
	}
	names := slices.Clone(conv.Queues)
	for _, d := range conv.DynamicQueues {
		names = append(names, d.Name)
	}
	states, err := t.admin.Queues(ctx, t.vhost)
	if err != nil {
		return err
	}
	byName := queuesByName(states)

	remaining := 0
	for _, q := range conv.Queues {
		gone, err := r.deleteTopologyQueue(ctx, p, t, q, byName)
		if err != nil {
			return err
		}
		if !gone {
			remaining++
		}
	}
	dynamicLeft, err := deleteDynamicQueues(ctx, t, conv, byName)
	if err != nil {
		return err
	}
	if remaining+dynamicLeft > 0 {
		return nil
	}
	if left, err := oldTypeQueuesLeft(ctx, t, names); err != nil || left {
		return err
	}
	conv.QueuesDeleted = true
	if err := r.writeStatus(ctx, p); err != nil {
		conv.QueuesDeleted = false
		return err
	}
	log.FromContext(ctx).Info("messaging queue conversion: the queues to convert are deleted; declaring them with the target type",
		"queues", len(names))
	return nil
}

// deleteDynamicQueues empties and deletes the runtime queues still of the old type, reporting how
// many are left.
func deleteDynamicQueues(ctx context.Context, t conversionTarget, conv *otilmv1alpha1.QueueConversionStatus, byName map[string]rabbitmq.QueueState) (int, error) {
	left := 0
	for _, d := range conv.DynamicQueues {
		s, exists := byName[d.Name]
		if !exists || queueType(s) == t.topo.QueueType {
			continue
		}
		left++
		if _, err := emptyAndDeleteQueue(ctx, t, conv.HoldToken, s); err != nil {
			return left, err
		}
	}
	return left, nil
}

// oldTypeQueuesLeft lists the broker again and reports whether any named queue still has the old
// type: the Topology Operator may have declared one again while its object was being deleted.
func oldTypeQueuesLeft(ctx context.Context, t conversionTarget, names []string) (bool, error) {
	states, err := t.admin.Queues(ctx, t.vhost)
	if err != nil {
		return false, err
	}
	byName := queuesByName(states)
	return slices.ContainsFunc(names, func(q string) bool {
		s, exists := byName[q]
		return exists && queueType(s) != t.topo.QueueType
	}), nil
}

// deleteTopologyQueue removes one topology queue and reports whether it is gone. Its Queue object
// is set to retain the broker queue before it is deleted, so its finalizer can never delete a
// queue that was already re-declared; the classic broker queue is emptied and deleted by the
// conversion itself.
func (r *Reconciler) deleteTopologyQueue(ctx context.Context, p *otilmv1alpha1.Platform, t conversionTarget, queue string, byName map[string]rabbitmq.QueueState) (bool, error) {
	queueObj, bindingObjs := topologyObjectsFor(p, queue)
	if queueObj == nil {
		return true, nil // the render declares no such queue: nothing of it to delete
	}
	live, err := r.liveQueueObjectType(ctx, p.Namespace, queueObj)
	if err != nil {
		return false, err
	}
	if live.exists && live.typ == t.topo.QueueType {
		return true, nil // already re-declared: never delete it again
	}
	if err := r.deleteTopologyObjects(ctx, bindingObjs); err != nil {
		return false, err
	}
	if s, exists := byName[queue]; exists && queueType(s) != t.topo.QueueType {
		gone, err := emptyAndDeleteQueue(ctx, t, p.Status.Upgrade.QueueConversion.HoldToken, s)
		if err != nil || !gone {
			return false, err
		}
	}
	if live.exists {
		if err := r.retainAndDeleteQueueObject(ctx, queueObj); err != nil {
			return false, err
		}
		return false, nil
	}
	return r.topologyObjectsGone(ctx, p.Namespace, bindingObjs)
}

// deleteTopologyObjects deletes topology objects; ones already gone are not an error.
func (r *Reconciler) deleteTopologyObjects(ctx context.Context, objs []client.Object) error {
	for _, obj := range objs {
		if err := r.deleteTopologyObject(ctx, obj); err != nil {
			return err
		}
	}
	return nil
}

// topologyObjectsGone reports whether none of the objects exists any more, finalizers included.
func (r *Reconciler) topologyObjectsGone(ctx context.Context, namespace string, objs []client.Object) (bool, error) {
	for _, obj := range objs {
		if exists, err := r.topologyObjectExists(ctx, namespace, obj); err != nil || exists {
			return false, err
		}
	}
	return true, nil
}

// retainAndDeleteQueueObject sets a Queue object's deletion policy to retain and deletes it, so its
// finalizer removes the object without touching the broker queue.
func (r *Reconciler) retainAndDeleteQueueObject(ctx context.Context, obj client.Object) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	u.SetNamespace(obj.GetNamespace())
	u.SetName(obj.GetName())
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"deletionPolicy":"retain"}}`))
	if err := r.Patch(ctx, u, patch); err != nil && !apierrors.IsNotFound(err) {
		return safeErrorf(err, "setting a messaging topology Queue to retain its queue failed (%s)", apiFailureReason(err))
	}
	return r.deleteTopologyObject(ctx, obj)
}

// liveQueueObject is what the cluster holds for one Queue object.
type liveQueueObject struct {
	exists bool
	typ    string
}

// liveQueueObjectType reads a Queue object's declared type; a terminating object still exists.
func (r *Reconciler) liveQueueObjectType(ctx context.Context, namespace string, obj client.Object) (liveQueueObject, error) {
	var u unstructured.Unstructured
	u.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: obj.GetName()}, &u); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return liveQueueObject{}, nil
		}
		return liveQueueObject{}, safeErrorf(err, "reading a messaging topology Queue to convert failed (%s)", apiFailureReason(err))
	}
	typ, _, _ := unstructured.NestedString(u.Object, "spec", "type")
	if typ == queueTypeClassic {
		typ = ""
	}
	return liveQueueObject{exists: true, typ: typ}, nil
}

// deleteTopologyObject deletes one topology object; one already gone is not an error.
func (r *Reconciler) deleteTopologyObject(ctx context.Context, obj client.Object) error {
	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return safeErrorf(err, "deleting a messaging topology %s to convert its queue failed (%s)",
			obj.GetObjectKind().GroupVersionKind().Kind, apiFailureReason(err))
	}
	return nil
}

// topologyObjectsFor returns the rendered Queue object of a topology queue and the Binding objects
// that target it. The render is the record of their identities.
func topologyObjectsFor(p *otilmv1alpha1.Platform, queue string) (client.Object, []client.Object) {
	var queueObj client.Object
	var bindings []client.Object
	for _, obj := range platformbuilder.ResolveManagedMessaging(p) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		switch u.GetKind() {
		case platformbuilder.ManagedMessagingQueueGVK().Kind:
			if name, _, _ := unstructured.NestedString(u.Object, "spec", "name"); name == queue {
				queueObj = u
			}
		case platformbuilder.ManagedMessagingBindingGVK().Kind:
			if dest, _, _ := unstructured.NestedString(u.Object, "spec", "destination"); dest == queue {
				bindings = append(bindings, u)
			}
		}
	}
	return queueObj, bindings
}

// installConversionHold declares the hold exchange and queue and points the platform's exchanges
// at it as their alternate exchange. Every call re-asserts all three.
func installConversionHold(ctx context.Context, t conversionTarget) error {
	if err := t.admin.DeclareExchange(ctx, t.vhost, conversionHoldName, "fanout"); err != nil {
		return err
	}
	if err := t.admin.DeclareQueue(ctx, t.vhost, conversionHoldName, map[string]any{queueArgType: queueTypeClassic}); err != nil {
		return err
	}
	if err := t.admin.CreateBinding(ctx, t.vhost, rabbitmq.Binding{Source: conversionHoldName, Destination: conversionHoldName}); err != nil {
		return err
	}
	names := make([]string, 0, len(t.topo.Exchanges))
	for _, e := range t.topo.Exchanges {
		names = append(names, regexp.QuoteMeta(e.Name))
	}
	return t.admin.PutPolicy(ctx, t.vhost, conversionPolicyName, rabbitmq.Policy{
		Pattern: "^(" + strings.Join(names, "|") + ")$", ApplyTo: "exchanges", Priority: conversionPolicyPriority,
		Definition: map[string]any{"alternate-exchange": conversionHoldName},
	})
}

// emptyAndDeleteQueue empties a queue and deletes it, reporting whether it is gone. Its bindings
// are removed first, so anything published for it from then on goes to the hold. A queue with a
// consumer attached (a connected remote proxy) is left to that consumer to drain; only a queue no
// one consumes has its messages moved into the hold, one at a time. It is deleted once it holds no
// ready and no unacknowledged message, and the delete is if-empty.
func emptyAndDeleteQueue(ctx context.Context, t conversionTarget, token string, s rabbitmq.QueueState) (bool, error) {
	bindings, err := t.admin.QueueBindings(ctx, t.vhost, s.Name)
	if err != nil {
		return false, ignoreMissingQueue(err)
	}
	for _, b := range bindings {
		if b.Source == "" {
			continue
		}
		if err := t.admin.DeleteBinding(ctx, t.vhost, b); err != nil {
			return false, err
		}
	}
	if s.MessagesUnacked > 0 || (s.MessagesReady > 0 && s.Consumers > 0) {
		return false, nil // its consumer is still settling or draining it
	}
	if s.MessagesReady > 0 {
		if _, err := moveMessages(ctx, t, s.Name, false, func(m *rabbitmq.Message) (string, rabbitmq.Message) {
			return conversionHoldName, holdCopy(m, s.Name, token)
		}); err != nil {
			return false, err
		}
		return false, nil // deleted on a later pass, from a fresh listing
	}
	err = t.admin.DeleteQueue(ctx, t.vhost, s.Name, true)
	var bErr *rabbitmq.Error
	if errors.As(err, &bErr) && bErr.StatusCode == http.StatusBadRequest {
		return false, nil // a message arrived after the listing: emptied again on the next pass
	}
	return err == nil, err
}

// ignoreMissingQueue treats a queue that is already gone as nothing to do.
func ignoreMissingQueue(err error) error {
	var bErr *rabbitmq.Error
	if errors.As(err, &bErr) && bErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

// moveMessages moves up to conversionMovesPerPass messages out of a queue no one consumes, at
// least once: each one is read and left in place, its copy published, and only then removed. It
// reports whether the queue is empty; a queue that no longer exists is empty. With dropUnrouted, a
// copy the broker cannot route anywhere is dropped (when it leaves the hold: the broker would have
// dropped it on arrival had the hold not caught it); otherwise an unrouted copy stops the move and
// the original stays.
func moveMessages(ctx context.Context, t conversionTarget, queue string, dropUnrouted bool, route func(*rabbitmq.Message) (string, rabbitmq.Message)) (bool, error) {
	for range conversionMovesPerPass {
		m, err := t.admin.PeekMessage(ctx, t.vhost, queue)
		if err != nil {
			return ignoreMissingQueue(err) == nil, ignoreMissingQueue(err)
		}
		if m == nil {
			return true, nil
		}
		exchange, copied := route(m)
		routed, err := t.admin.Publish(ctx, t.vhost, exchange, copied)
		if err != nil {
			return false, err
		}
		if !routed && !dropUnrouted {
			return false, fmt.Errorf("a message moved out of queue %q was not routed to the hold queue", queue)
		}
		if !routed {
			log.FromContext(ctx).Info("messaging queue conversion: a held message has no route any more and is dropped")
		}
		if err := t.admin.DropMessage(ctx, t.vhost, queue); err != nil {
			return false, err
		}
	}
	return false, nil
}

// holdCopy is a message moved into the hold, marked with the queue it came from and the
// conversion's token.
func holdCopy(m *rabbitmq.Message, queue, token string) rabbitmq.Message {
	props := withoutUserID(m.Properties)
	headers := cloneMap(mapValue(props["headers"]))
	headers[headerHeldQueue] = queue
	headers[headerHeldToken] = token
	props["headers"] = headers
	return rabbitmq.Message{RoutingKey: m.RoutingKey, Properties: props, Payload: m.Payload}
}

// releaseCopy is a held message returned to where it belongs. One the conversion moved carries
// its queue and the conversion's token, and goes straight back to that queue; any other message
// was caught by the alternate exchange and is published again with its own exchange and routing
// key.
func releaseCopy(m *rabbitmq.Message, token string) (string, rabbitmq.Message) {
	props := withoutUserID(m.Properties)
	headers := cloneMap(mapValue(props["headers"]))
	exchange, routingKey := m.Exchange, m.RoutingKey
	if queue, held := headers[headerHeldQueue].(string); held && token != "" && headers[headerHeldToken] == token {
		exchange, routingKey = "", queue
		delete(headers, headerHeldQueue)
		delete(headers, headerHeldToken)
	}
	if exchange == conversionHoldName {
		exchange, routingKey = "", "" // only a forged copy points back at the hold: it has no route
	}
	if len(headers) == 0 {
		delete(props, "headers")
	} else {
		props["headers"] = headers
	}
	return exchange, rabbitmq.Message{RoutingKey: routingKey, Properties: props, Payload: m.Payload}
}

// restoreAfterConversion declares the runtime queues with the target type, re-creates the captured
// bindings, verifies both on the broker, removes the alternate exchange, returns the held messages
// and deletes the hold. It reports whether all of that is done; every step may be repeated, so a
// restart at any point resumes it.
func (r *Reconciler) restoreAfterConversion(ctx context.Context, p *otilmv1alpha1.Platform, t conversionTarget) (bool, error) {
	conv := p.Status.Upgrade.QueueConversion
	for _, d := range conv.DynamicQueues {
		args, err := jsonMap(d.Arguments)
		if err != nil {
			return false, err
		}
		if args == nil {
			args = map[string]any{}
		}
		args[queueArgType] = t.topo.QueueType
		if err := t.admin.DeclareQueue(ctx, t.vhost, d.Name, args); err != nil {
			return false, err
		}
	}
	for _, pb := range conv.PreservedBindings {
		b, err := brokerBinding(pb)
		if err != nil {
			return false, err
		}
		if err := t.admin.CreateBinding(ctx, t.vhost, b); err != nil {
			return false, err
		}
	}
	if err := verifyConversion(ctx, t, conv); err != nil {
		return false, err
	}
	if err := t.admin.DeletePolicy(ctx, t.vhost, conversionPolicyName); err != nil {
		return false, err
	}
	empty, err := moveMessages(ctx, t, conversionHoldName, true, func(m *rabbitmq.Message) (string, rabbitmq.Message) {
		return releaseCopy(m, conv.HoldToken)
	})
	if err != nil || !empty {
		return false, err
	}
	if err := t.admin.DeleteQueue(ctx, t.vhost, conversionHoldName, true); err != nil {
		return false, err
	}
	if err := t.admin.DeleteExchange(ctx, t.vhost, conversionHoldName); err != nil {
		return false, err
	}
	conv.Restored = true
	if err := r.writeStatus(ctx, p); err != nil {
		conv.Restored = false
		return false, err
	}
	log.FromContext(ctx).Info("messaging queue conversion: queues re-declared, bindings and held messages restored")
	return true, nil
}

// verifyConversion checks on the broker that every converted queue has the target type and that
// every captured binding is back.
func verifyConversion(ctx context.Context, t conversionTarget, conv *otilmv1alpha1.QueueConversionStatus) error {
	states, err := t.admin.Queues(ctx, t.vhost)
	if err != nil {
		return err
	}
	byName := queuesByName(states)
	names := slices.Clone(conv.Queues)
	for _, d := range conv.DynamicQueues {
		names = append(names, d.Name)
	}
	for _, q := range names {
		if s, ok := byName[q]; !ok || queueType(s) != t.topo.QueueType {
			return fmt.Errorf("the broker does not report queue %q as %s yet", q, t.topo.QueueType)
		}
	}
	byQueue := map[string][]rabbitmq.Binding{}
	for _, pb := range conv.PreservedBindings {
		if _, read := byQueue[pb.Destination]; read {
			continue
		}
		bindings, err := t.admin.QueueBindings(ctx, t.vhost, pb.Destination)
		if err != nil {
			return err
		}
		byQueue[pb.Destination] = bindings
	}
	for _, pb := range conv.PreservedBindings {
		if !slices.ContainsFunc(byQueue[pb.Destination], func(b rabbitmq.Binding) bool {
			return b.Source == pb.Source && b.RoutingKey == pb.RoutingKey
		}) {
			return fmt.Errorf("the broker does not report the binding of queue %q with routing key %q yet", pb.Destination, pb.RoutingKey)
		}
	}
	return nil
}

// conversionWithheld names the topology objects the render must not apply during a conversion.
// Until the queues to convert are deleted: their Queue and Binding objects (their target spec would
// be refused, or re-create what is being deleted) and the Vhost (a quorum default would make an
// untyped re-declare of a surviving classic queue fail). Until the held messages are back: the
// RabbitmqCluster, whose configuration change restarts the broker.
func conversionWithheld(p *otilmv1alpha1.Platform) map[string]struct{} {
	if !queueConversionInFlight(p) || p.Status.Upgrade.QueueConversion.Restored {
		return nil
	}
	conv := p.Status.Upgrade.QueueConversion
	held := map[string]struct{}{}
	for _, obj := range platformbuilder.ResolveManagedMessaging(p) {
		gvk := obj.GetObjectKind().GroupVersionKind()
		if gvk == platformbuilder.ManagedMessagingClusterGVK() || (!conv.QueuesDeleted && gvk == platformbuilder.ManagedMessagingVhostGVK()) {
			held[managedObjectIdentity(obj)] = struct{}{}
		}
	}
	if conv.QueuesDeleted {
		return held
	}
	for _, q := range conv.Queues {
		queueObj, bindings := topologyObjectsFor(p, q)
		if queueObj != nil {
			bindings = append(bindings, queueObj)
		}
		for _, obj := range bindings {
			held[managedObjectIdentity(obj)] = struct{}{}
		}
	}
	return held
}

// queuesByName indexes the broker's queues by name.
func queuesByName(states []rabbitmq.QueueState) map[string]rabbitmq.QueueState {
	byName := make(map[string]rabbitmq.QueueState, len(states))
	for _, s := range states {
		byName[s.Name] = s
	}
	return byName
}

// queueType is a queue's type as the topology writes it: "" for classic.
func queueType(s rabbitmq.QueueState) string {
	if s.Type == queueTypeClassic {
		return ""
	}
	return s.Type
}

// convertedQueue records a runtime queue and its arguments, without its type.
func convertedQueue(s rabbitmq.QueueState) (otilmv1alpha1.ConvertedQueue, error) {
	cq := otilmv1alpha1.ConvertedQueue{Name: s.Name}
	args := cloneMap(s.Arguments)
	delete(args, queueArgType)
	if len(args) > 0 {
		raw, err := json.Marshal(args)
		if err != nil {
			return cq, fmt.Errorf("recording the arguments of queue %q: %w", s.Name, err)
		}
		cq.Arguments = &apiextensionsv1.JSON{Raw: raw}
	}
	return cq, nil
}

// randomToken returns a fresh random hex token.
func randomToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating the queue conversion's hold token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// declaredBindings indexes the topology's own bindings.
func declaredBindings(topo bom.MessagingTopology) map[string]bool {
	declared := make(map[string]bool, len(topo.Bindings))
	for _, b := range topo.Bindings {
		declared[bindingKey(b.Source, b.Destination, b.RoutingKey)] = true
	}
	return declared
}

func bindingKey(source, destination, routingKey string) string {
	return source + "\x00" + destination + "\x00" + routingKey
}

// preservedBinding converts a broker binding into its status record.
func preservedBinding(b rabbitmq.Binding) (otilmv1alpha1.PreservedBinding, error) {
	pb := otilmv1alpha1.PreservedBinding{Source: b.Source, Destination: b.Destination, RoutingKey: b.RoutingKey}
	if len(b.Arguments) > 0 {
		raw, err := json.Marshal(b.Arguments)
		if err != nil {
			return pb, fmt.Errorf("recording the arguments of a binding of queue %q: %w", b.Destination, err)
		}
		pb.Arguments = &apiextensionsv1.JSON{Raw: raw}
	}
	return pb, nil
}

// brokerBinding converts a status record back into a broker binding.
func brokerBinding(pb otilmv1alpha1.PreservedBinding) (rabbitmq.Binding, error) {
	args, err := jsonMap(pb.Arguments)
	if err != nil {
		return rabbitmq.Binding{}, fmt.Errorf("reading the recorded arguments of a binding of queue %q: %w", pb.Destination, err)
	}
	return rabbitmq.Binding{Source: pb.Source, Destination: pb.Destination, RoutingKey: pb.RoutingKey, Arguments: args}, nil
}

// jsonMap decodes recorded arguments; nil when none were recorded.
func jsonMap(j *apiextensionsv1.JSON) (map[string]any, error) {
	if j == nil || len(j.Raw) == 0 {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(j.Raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// withoutUserID copies message properties without the user-id: the broker validates it against
// the publishing user, so a copy the operator publishes cannot carry another user's.
func withoutUserID(props map[string]any) map[string]any {
	out := cloneMap(props)
	delete(out, "user_id")
	return out
}

func mapValue(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// cutoverQueueConversion runs the conversion part of the cutover and reports whether it is done.
// A step that cannot complete yet (a broker that does not answer, a queue still emptying, a Queue
// object still behind its finalizer) is a wait, recorded on the migration condition, never a
// degraded platform: the conversion fails closed and retries, as the drain does.
func (r *Reconciler) cutoverQueueConversion(ctx context.Context, p *otilmv1alpha1.Platform) (bool, bool, ctrl.Result, error) {
	converted, cerr := r.convertQueuesInPlace(ctx, p)
	if converted {
		return true, false, ctrl.Result{}, nil
	}
	message := fmt.Sprintf("%s (converting the queues in place)", migrationPhaseMessage(p.Status.Upgrade))
	if cerr != nil {
		log.FromContext(ctx).Info("messaging queue conversion: a step did not complete; retrying",
			"phase", otilmv1alpha1.MigrationPhaseCuttingOver, "cause", cerr.Error())
		message = fmt.Sprintf("%s (converting the queues in place; waiting: %s)", migrationPhaseMessage(p.Status.Upgrade), cerr)
	}
	c := meta.FindStatusCondition(p.Status.Conditions, conditionMessagingMigration)
	if c == nil || c.Message != message {
		if err := r.writeMigrationState(ctx, p, metav1.ConditionTrue, string(otilmv1alpha1.MigrationPhaseCuttingOver), message); err != nil {
			res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
			return false, true, res, aerr
		}
	}
	return false, false, ctrl.Result{}, nil
}
