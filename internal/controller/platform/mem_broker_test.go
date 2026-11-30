/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/OmniTrustILM/operator/internal/rabbitmq"
)

// memBroker is an in-memory RabbitMQ vhost for the queue-conversion tests: queues with a type and
// messages, exchanges with bindings (direct, topic and fanout routing), and moves between queues.
// It models what the conversion relies on — routing to every matching binding, if-empty
// deletes, and a queue's bindings going with it — and nothing more. Every method ignores the vhost.
type memBroker struct {
	mu        sync.Mutex
	queues    map[string]*memQueue
	exchanges map[string]string
	bindings  []rabbitmq.Binding
	// failDeclare, when set, fails every queue declaration (a broker refusing the step).
	failDeclare bool
}

// memMessage is one message: the routing key it was published with and its payload.
type memMessage struct {
	RoutingKey string
	Payload    string
}

// memQueue is one queue: its type ("" is classic), arguments, messages (head first), attached
// consumers and unacknowledged deliveries.
type memQueue struct {
	typ       string
	args      map[string]any
	messages  []memMessage
	consumers int64
	unacked   int64
}

func newMemBroker() *memBroker {
	return &memBroker{queues: map[string]*memQueue{}, exchanges: map[string]string{}}
}

// addQueue declares a queue of the given type holding the given payloads.
func (b *memBroker) addQueue(name, typ string, payloads ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := &memQueue{typ: typ}
	for _, p := range payloads {
		q.messages = append(q.messages, memMessage{RoutingKey: name, Payload: p})
	}
	b.queues[name] = q
}

// bind adds a binding, declaring a missing source exchange of the given kind.
func (b *memBroker) bind(source, kind, queue, key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.exchanges[source]; !ok {
		b.exchanges[source] = kind
	}
	b.addBinding(rabbitmq.Binding{Source: source, Destination: queue, RoutingKey: key})
}

func (b *memBroker) addBinding(nb rabbitmq.Binding) {
	for _, existing := range b.bindings {
		if existing.Source == nb.Source && existing.Destination == nb.Destination && existing.RoutingKey == nb.RoutingKey {
			return
		}
	}
	b.bindings = append(b.bindings, nb)
}

// queueState returns a queue's type and payloads, and whether it exists.
func (b *memBroker) queueState(name string) (string, []string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q, ok := b.queues[name]
	if !ok {
		return "", nil, false
	}
	payloads := make([]string, 0, len(q.messages))
	for _, m := range q.messages {
		payloads = append(payloads, m.Payload)
	}
	return q.typ, payloads, true
}

// hasProxyBinding reports whether the proxy exchange binds queue with key.
func (b *memBroker) hasProxyBinding(queue, key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.bindings, func(x rabbitmq.Binding) bool {
		return x.Source == exchangeIlmProxy && x.Destination == queue && x.RoutingKey == key
	})
}

// publish routes a message as a producer would.
func (b *memBroker) publish(exchange, key, payload string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.route(exchange, memMessage{RoutingKey: key, Payload: payload})
}

func (b *memBroker) Queues(context.Context, string) ([]rabbitmq.QueueState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]rabbitmq.QueueState, 0, len(b.queues))
	for name, q := range b.queues {
		typ := q.typ
		if typ == "" {
			typ = queueTypeClassic
		}
		out = append(out, rabbitmq.QueueState{Name: name, Type: typ, MessagesReady: int64(len(q.messages)),
			MessagesUnacked: q.unacked, Consumers: q.consumers, Arguments: q.args})
	}
	slices.SortFunc(out, func(x, y rabbitmq.QueueState) int { return strings.Compare(x.Name, y.Name) })
	return out, nil
}

// attach sets a queue's consumer count and unacknowledged deliveries.
func (b *memBroker) attach(queue string, consumers, unacked int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queues[queue].consumers, b.queues[queue].unacked = consumers, unacked
}

// consume takes every message off a queue, as an attached consumer would.
func (b *memBroker) consume(queue string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queues[queue].messages, b.queues[queue].unacked = nil, 0
}

// queueArgs returns a queue's arguments.
func (b *memBroker) queueArgs(queue string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.queues[queue].args
}

func (b *memBroker) BoundQueues(_ context.Context, _, exchange string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, x := range b.bindings {
		if x.Source == exchange && !slices.Contains(out, x.Destination) {
			out = append(out, x.Destination)
		}
	}
	return out, nil
}

func (b *memBroker) Connections(context.Context, string) (int, error) { return 0, nil }
func (b *memBroker) CloseConnections(context.Context, string) error   { return nil }

func (b *memBroker) QueueBindings(_ context.Context, _, queue string) ([]rabbitmq.Binding, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.queues[queue]; !ok {
		return nil, &rabbitmq.Error{StatusCode: http.StatusNotFound, Message: "no queue"}
	}
	out := []rabbitmq.Binding{{Source: "", Destination: queue, RoutingKey: queue}}
	for _, x := range b.bindings {
		if x.Destination == queue {
			x.PropertiesKey = x.RoutingKey
			out = append(out, x)
		}
	}
	return out, nil
}

func (b *memBroker) CreateBinding(_ context.Context, _ string, nb rabbitmq.Binding) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.queues[nb.Destination]; !ok {
		return &rabbitmq.Error{StatusCode: http.StatusNotFound, Message: "no queue"}
	}
	b.addBinding(nb)
	return nil
}

func (b *memBroker) DeleteBinding(_ context.Context, _ string, x rabbitmq.Binding) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bindings = slices.DeleteFunc(b.bindings, func(y rabbitmq.Binding) bool {
		return y.Source == x.Source && y.Destination == x.Destination && y.RoutingKey == x.PropertiesKey
	})
	return nil
}

func (b *memBroker) DeclareQueue(_ context.Context, _, name string, args map[string]any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failDeclare {
		return &rabbitmq.Error{StatusCode: http.StatusInternalServerError, Message: "declare refused", Retryable: true}
	}
	typ, _ := args[queueArgType].(string)
	if typ == queueTypeClassic {
		typ = ""
	}
	if q, ok := b.queues[name]; ok {
		if q.typ != typ {
			return &rabbitmq.Error{StatusCode: http.StatusBadRequest, Message: "inequivalent arg x-queue-type"}
		}
		return nil
	}
	rest := map[string]any{}
	for k, v := range args {
		if k != queueArgType {
			rest[k] = v
		}
	}
	b.queues[name] = &memQueue{typ: typ, args: rest}
	return nil
}

func (b *memBroker) DeleteQueue(_ context.Context, _, name string, ifEmpty bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	q, ok := b.queues[name]
	if !ok {
		return nil
	}
	if ifEmpty && len(q.messages)+int(q.unacked) > 0 {
		return &rabbitmq.Error{StatusCode: http.StatusBadRequest, Message: "queue not empty"}
	}
	delete(b.queues, name)
	b.bindings = slices.DeleteFunc(b.bindings, func(x rabbitmq.Binding) bool { return x.Destination == name })
	return nil
}

// Move implements rabbitmq.Mover: messages go from the head of one queue to the tail of another.
func (b *memBroker) Move(_ context.Context, from, to string, limit int) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	src, ok := b.queues[from]
	if !ok {
		return true, nil
	}
	dst, ok := b.queues[to]
	if !ok && len(src.messages) > 0 {
		return false, &rabbitmq.Error{Message: "a moved message had no queue to go to"}
	}
	for range limit {
		if len(src.messages) == 0 {
			return true, nil
		}
		dst.messages = append(dst.messages, src.messages[0])
		src.messages = src.messages[1:]
	}
	return len(src.messages) == 0, nil
}

// Close implements rabbitmq.Mover.
func (b *memBroker) Close() error { return nil }

// mover returns the broker as the reconciler's AMQP mover factory.
func (b *memBroker) mover() brokerMoverFactory {
	return func(string, int32, string, string, string) (rabbitmq.Mover, error) { return b, nil }
}

// route delivers m to every queue a binding of exchange matches; "" is the default exchange.
func (b *memBroker) route(exchange string, m memMessage) bool {
	if exchange == "" {
		if q, ok := b.queues[m.RoutingKey]; ok {
			q.messages = append(q.messages, m)
			return true
		}
		return false
	}
	routed := false
	for _, x := range b.bindings {
		if x.Source != exchange || !matches(b.exchanges[exchange], x.RoutingKey, m.RoutingKey) {
			continue
		}
		if q, ok := b.queues[x.Destination]; ok {
			q.messages = append(q.messages, m)
			routed = true
		}
	}
	return routed
}

// matches applies an exchange type's routing rule.
func matches(kind, bindingKey, routingKey string) bool {
	switch kind {
	case "fanout":
		return true
	case "topic":
		return topicMatches(strings.Split(bindingKey, "."), strings.Split(routingKey, "."))
	default:
		return bindingKey == routingKey
	}
}

func topicMatches(pattern, words []string) bool {
	if len(pattern) == 0 {
		return len(words) == 0
	}
	switch pattern[0] {
	case "#":
		for i := 0; i <= len(words); i++ {
			if topicMatches(pattern[1:], words[i:]) {
				return true
			}
		}
		return false
	case "*":
		return len(words) > 0 && topicMatches(pattern[1:], words[1:])
	default:
		return len(words) > 0 && words[0] == pattern[0] && topicMatches(pattern[1:], words[1:])
	}
}
