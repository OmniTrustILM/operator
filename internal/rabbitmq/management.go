/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

// Package rabbitmq provides a read-mostly client for RabbitMQ's HTTP management API,
// used to observe a vhost's queue depths and client connections.
//
// SECURITY: the broker's management endpoint, vhost and administrator credentials are
// in-memory inputs only. No value returned by this package — least of all an error — may
// carry the host, the vhost, the username or the password, because callers place errors in
// status conditions, events and logs.
package rabbitmq

import (
	"context"
	"fmt"
)

// BrokerAdmin is the subset of RabbitMQ's HTTP management API the migration needs.
//
// Implementations must FAIL CLOSED: an error must never be reported as "drained". Anything
// the broker did not affirmatively report — an unreachable broker, a non-2xx status, a body
// that does not parse, a queue entry missing its depth fields — is an error, never a zero
// value. A caller polling for emptiness may treat only a successful, complete answer as
// evidence that a vhost is idle.
type BrokerAdmin interface {
	// Queues returns every queue on the vhost with its ready and unacknowledged depths
	// and its consumer count.
	Queues(ctx context.Context, vhost string) ([]QueueState, error)
	// BoundQueues returns the destination queue names bound from the given exchange on
	// the vhost — how dynamic per-proxy queues are discovered (never by name matching).
	BoundQueues(ctx context.Context, vhost, exchange string) ([]string, error)
	// Connections returns the number of client connections currently open on the vhost.
	Connections(ctx context.Context, vhost string) (int, error)
	// CloseConnections force-closes every client connection on the vhost. Used only on
	// the force path.
	CloseConnections(ctx context.Context, vhost string) error
	// QueueBindings returns every binding whose destination is the queue, the default
	// exchange's included (Source "").
	QueueBindings(ctx context.Context, vhost, queue string) ([]Binding, error)
	// CreateBinding binds a queue to an exchange.
	CreateBinding(ctx context.Context, vhost string, b Binding) error
	// DeleteBinding removes a binding listed by QueueBindings; one already gone is success.
	DeleteBinding(ctx context.Context, vhost string, b Binding) error
	// DeclareExchange declares a durable exchange of the given type.
	DeclareExchange(ctx context.Context, vhost, name, kind string) error
	// DeleteExchange deletes an exchange; one already gone is success.
	DeleteExchange(ctx context.Context, vhost, name string) error
	// DeclareQueue declares a durable queue with the given arguments (x-queue-type included).
	DeclareQueue(ctx context.Context, vhost, name string, arguments map[string]any) error
	// DeleteQueue deletes a queue, only while it is empty when ifEmpty is set; one already gone
	// is success. RabbitMQ refuses if-empty on a quorum queue.
	DeleteQueue(ctx context.Context, vhost, name string, ifEmpty bool) error
	// PutPolicy creates or replaces a policy.
	PutPolicy(ctx context.Context, vhost, name string, policy Policy) error
	// DeletePolicy deletes a policy; one already gone is success.
	DeletePolicy(ctx context.Context, vhost, name string) error
	// PeekMessage returns the queue's first message and leaves it there, or nil when the queue
	// is empty.
	PeekMessage(ctx context.Context, vhost, queue string) (*Message, error)
	// DropMessage removes the queue's first message.
	DropMessage(ctx context.Context, vhost, queue string) error
	// Publish publishes a message to an exchange and reports whether the broker routed it to
	// any queue.
	Publish(ctx context.Context, vhost, exchange string, m Message) (bool, error)
}

// Binding is one exchange-to-queue binding.
type Binding struct {
	// Source is the source exchange; "" is the default exchange.
	Source string
	// Destination is the destination queue.
	Destination string
	// RoutingKey is the binding's routing key.
	RoutingKey string
	// Arguments are the binding's arguments, if any.
	Arguments map[string]any
	// PropertiesKey identifies the binding to DeleteBinding; set on bindings the broker lists.
	PropertiesKey string
}

// Policy is a policy definition: which objects it applies to and the settings it gives them.
type Policy struct {
	// Pattern is the regular expression on object names.
	Pattern string `json:"pattern"`
	// ApplyTo is "exchanges", "queues" or "all".
	ApplyTo string `json:"apply-to"`
	// Priority orders policies matching the same object; the highest applies.
	Priority int `json:"priority"`
	// Definition holds the policy's keys, e.g. alternate-exchange.
	Definition map[string]any `json:"definition"`
}

// Message is one message as the broker reports it: the exchange and routing key it was published
// with, its properties, and its payload in base64.
type Message struct {
	// Exchange is the exchange the message was published to.
	Exchange string
	// RoutingKey is the routing key it was published with.
	RoutingKey string
	// Properties are its AMQP properties (headers included).
	Properties map[string]any
	// Payload is the message body, base64-encoded.
	Payload string
}

// QueueState is one queue's drain-relevant state: how many messages the broker still holds
// for it, ready plus unacknowledged. A queue is drained only when both depths are zero.
//
// Neither the drain nor the cleanup may gate on Consumers: a healthy remote proxy is permanently
// attached to its own queue, so waiting for zero consumers would deadlock the migration against
// the very clients it exists to keep serving. What gates the cleanup is the count of open
// CONNECTIONS on the virtual host (BrokerAdmin.Connections). An in-place queue conversion reads
// Consumers only to decide whether it may move a queue's messages itself or must let its consumer
// drain it.
type QueueState struct {
	// Name is the queue name as reported by the broker.
	Name string
	// Type is the queue type ("classic", "quorum", "stream").
	Type string
	// MessagesReady is the number of messages ready for delivery.
	MessagesReady int64
	// MessagesUnacked is the number of messages delivered but not yet acknowledged.
	MessagesUnacked int64
	// Consumers is the number of consumers attached to the queue.
	Consumers int64
	// Arguments are the queue's declared arguments.
	Arguments map[string]any
}

// Error is the only error type this package returns. It carries a generic, leak-free message
// plus at most the HTTP status code, and it tells the caller whether retrying is worthwhile.
//
// SECURITY: Message is a fixed phrase chosen by this package. It never embeds the broker
// host, the vhost, the exchange, the credentials, or any part of the broker's response body.
type Error struct {
	// StatusCode is the HTTP status the broker returned, or 0 when the call never completed.
	StatusCode int
	// Message is a generic description of the failed step.
	Message string
	// Retryable reports whether the failure may resolve on its own (transport hiccups,
	// 5xx responses, unparseable bodies) as opposed to a deterministic rejection.
	Retryable bool
}

// Error implements the error interface.
func (e *Error) Error() string {
	suffix := ""
	if e.Retryable {
		suffix = " (retryable)"
	}
	if e.StatusCode == 0 {
		return fmt.Sprintf("broker error: %s%s", e.Message, suffix)
	}
	return fmt.Sprintf("broker error %d: %s%s", e.StatusCode, e.Message, suffix)
}
