/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package rabbitmq

// topology.go holds the management API writes an in-place queue conversion needs: bindings,
// a hold exchange and queue, a policy, and moving single messages. Like the reads, every error is
// a leak-free *Error.

import (
	"context"
	"errors"
	"net/http"
)

// Operation labels for the topology writes.
const (
	opQueueBindings  = "queue binding listing"
	opCreateBinding  = "binding creation"
	opDeleteBinding  = "binding deletion"
	opDeclareExch    = "exchange declaration"
	opDeleteExch     = "exchange deletion"
	opDeclareQueue   = "queue declaration"
	opDeleteQueue    = "queue deletion"
	opPutPolicy      = "policy update"
	opDeletePolicy   = "policy deletion"
	opPeekMessage    = "message read"
	opDropMessage    = "message removal"
	opPublishMessage = "message publish"
)

// Message acknowledgement modes of the queue "get" endpoint.
const (
	ackRequeue = "ack_requeue_true"
	ackDrop    = "ack_requeue_false"
)

// defaultExchangePath is how the management API names the default exchange in a path.
const defaultExchangePath = "amq.default"

type queueBindingRepr struct {
	Source          string         `json:"source"`
	Destination     string         `json:"destination"`
	DestinationType string         `json:"destination_type"`
	RoutingKey      string         `json:"routing_key"`
	Arguments       map[string]any `json:"arguments"`
	PropertiesKey   string         `json:"properties_key"`
}

type messageRepr struct {
	Exchange        string         `json:"exchange"`
	RoutingKey      string         `json:"routing_key"`
	Properties      map[string]any `json:"properties"`
	Payload         string         `json:"payload"`
	PayloadEncoding string         `json:"payload_encoding"`
}

type getRequest struct {
	Count    int    `json:"count"`
	AckMode  string `json:"ackmode"`
	Encoding string `json:"encoding"`
}

type publishRequest struct {
	Properties      map[string]any `json:"properties"`
	RoutingKey      string         `json:"routing_key"`
	Payload         string         `json:"payload"`
	PayloadEncoding string         `json:"payload_encoding"`
}

type publishResponse struct {
	Routed *bool `json:"routed"`
}

// QueueBindings implements BrokerAdmin: GET /api/queues/<vhost>/<queue>/bindings.
func (c *Client) QueueBindings(ctx context.Context, vhost, queue string) ([]Binding, error) {
	var reprs []queueBindingRepr
	if err := c.do(ctx, http.MethodGet, managementPath("queues", vhost, queue, "bindings"), opQueueBindings, &reprs); err != nil {
		return nil, err
	}
	bindings := make([]Binding, 0, len(reprs))
	for _, r := range reprs {
		if r.Destination == "" || r.DestinationType != destinationTypeQueue {
			return nil, incompleteErr(opQueueBindings)
		}
		bindings = append(bindings, Binding{
			Source: r.Source, Destination: r.Destination, RoutingKey: r.RoutingKey, Arguments: r.Arguments,
			PropertiesKey: r.PropertiesKey,
		})
	}
	return bindings, nil
}

// CreateBinding implements BrokerAdmin: POST /api/bindings/<vhost>/e/<source>/q/<destination>.
func (c *Client) CreateBinding(ctx context.Context, vhost string, b Binding) error {
	body := map[string]any{"routing_key": b.RoutingKey, "arguments": nonNil(b.Arguments)}
	return c.doWithBody(ctx, http.MethodPost, managementPath("bindings", vhost, "e", b.Source, "q", b.Destination),
		opCreateBinding, body, nil)
}

// DeleteBinding implements BrokerAdmin:
// DELETE /api/bindings/<vhost>/e/<source>/q/<destination>/<properties key>.
func (c *Client) DeleteBinding(ctx context.Context, vhost string, b Binding) error {
	path := managementPath("bindings", vhost, "e", b.Source, "q", b.Destination, b.PropertiesKey)
	return ignoreNotFound(c.do(ctx, http.MethodDelete, path, opDeleteBinding, nil))
}

// DeclareExchange implements BrokerAdmin: PUT /api/exchanges/<vhost>/<name>.
func (c *Client) DeclareExchange(ctx context.Context, vhost, name, kind string) error {
	body := map[string]any{"type": kind, "durable": true}
	return c.doWithBody(ctx, http.MethodPut, managementPath("exchanges", vhost, name), opDeclareExch, body, nil)
}

// DeleteExchange implements BrokerAdmin: DELETE /api/exchanges/<vhost>/<name>.
func (c *Client) DeleteExchange(ctx context.Context, vhost, name string) error {
	return ignoreNotFound(c.do(ctx, http.MethodDelete, managementPath("exchanges", vhost, name), opDeleteExch, nil))
}

// DeclareQueue implements BrokerAdmin: PUT /api/queues/<vhost>/<name>.
func (c *Client) DeclareQueue(ctx context.Context, vhost, name string, arguments map[string]any) error {
	body := map[string]any{"durable": true, "auto_delete": false, "arguments": nonNil(arguments)}
	return c.doWithBody(ctx, http.MethodPut, managementPath("queues", vhost, name), opDeclareQueue, body, nil)
}

// DeleteQueue implements BrokerAdmin: DELETE /api/queues/<vhost>/<name>, with if-empty=true when
// asked.
func (c *Client) DeleteQueue(ctx context.Context, vhost, name string, ifEmpty bool) error {
	path := managementPath("queues", vhost, name)
	if ifEmpty {
		path += "?if-empty=true"
	}
	return ignoreNotFound(c.do(ctx, http.MethodDelete, path, opDeleteQueue, nil))
}

// PutPolicy implements BrokerAdmin: PUT /api/policies/<vhost>/<name>.
func (c *Client) PutPolicy(ctx context.Context, vhost, name string, policy Policy) error {
	return c.doWithBody(ctx, http.MethodPut, managementPath("policies", vhost, name), opPutPolicy, policy, nil)
}

// DeletePolicy implements BrokerAdmin: DELETE /api/policies/<vhost>/<name>.
func (c *Client) DeletePolicy(ctx context.Context, vhost, name string) error {
	return ignoreNotFound(c.do(ctx, http.MethodDelete, managementPath("policies", vhost, name), opDeletePolicy, nil))
}

// PeekMessage implements BrokerAdmin: POST /api/queues/<vhost>/<queue>/get with the message
// requeued, base64-encoded.
func (c *Client) PeekMessage(ctx context.Context, vhost, queue string) (*Message, error) {
	var reprs []messageRepr
	req := getRequest{Count: 1, AckMode: ackRequeue, Encoding: "base64"}
	if err := c.doWithBody(ctx, http.MethodPost, managementPath("queues", vhost, queue, "get"), opPeekMessage, req, &reprs); err != nil {
		return nil, err
	}
	if len(reprs) == 0 {
		return nil, nil
	}
	r := reprs[0]
	if r.PayloadEncoding != "base64" {
		return nil, incompleteErr(opPeekMessage)
	}
	return &Message{Exchange: r.Exchange, RoutingKey: r.RoutingKey, Properties: r.Properties, Payload: r.Payload}, nil
}

// DropMessage implements BrokerAdmin: POST /api/queues/<vhost>/<queue>/get without requeueing.
func (c *Client) DropMessage(ctx context.Context, vhost, queue string) error {
	var reprs []messageRepr
	req := getRequest{Count: 1, AckMode: ackDrop, Encoding: "base64"}
	return c.doWithBody(ctx, http.MethodPost, managementPath("queues", vhost, queue, "get"), opDropMessage, req, &reprs)
}

// Publish implements BrokerAdmin: POST /api/exchanges/<vhost>/<exchange>/publish. It reports
// whether the broker routed the message to any queue; an answer without that flag is an error.
func (c *Client) Publish(ctx context.Context, vhost, exchange string, m Message) (bool, error) {
	if exchange == "" {
		exchange = defaultExchangePath
	}
	var resp publishResponse
	req := publishRequest{Properties: nonNil(m.Properties), RoutingKey: m.RoutingKey, Payload: m.Payload, PayloadEncoding: "base64"}
	if err := c.doWithBody(ctx, http.MethodPost, managementPath("exchanges", vhost, exchange, "publish"),
		opPublishMessage, req, &resp); err != nil {
		return false, err
	}
	if resp.Routed == nil {
		return false, incompleteErr(opPublishMessage)
	}
	return *resp.Routed, nil
}

// ignoreNotFound treats a 404 from a delete as success: the object is already gone.
func ignoreNotFound(err error) error {
	var bErr *Error
	if errors.As(err, &bErr) && bErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

// nonNil returns an empty map for nil, so the broker receives {} rather than null.
func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
