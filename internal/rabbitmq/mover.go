/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package rabbitmq

// mover.go moves messages from one queue to another over AMQP, one delivery at a time: the
// delivery is taken unacknowledged, its copy is published with publisher confirms and the
// mandatory flag, and only a copy the broker confirms and routed lets the delivery be
// acknowledged. Anything else rejects it back onto its queue. No message is ever removed that was
// not copied first.
//
// SECURITY: errors carry fixed phrases only, never the host, the vhost or a credential.

import (
	"context"
	"errors"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Mover moves messages between queues on one virtual host.
type Mover interface {
	// Move moves up to limit messages from queue from to queue to and reports whether from is
	// empty. A queue that does not exist is empty.
	Move(ctx context.Context, from, to string, limit int) (bool, error)
	// Close releases the connection.
	Close() error
}

// moveChannel is the part of an AMQP channel a move uses.
type moveChannel interface {
	Get(queue string, autoAck bool) (amqp.Delivery, bool, error)
	PublishWithContext(ctx context.Context, exchange, key string, mandatory, immediate bool, msg amqp.Publishing) error
}

// amqpMover is the production Mover over one AMQP connection.
type amqpMover struct {
	conn *amqp.Connection
}

// confirmTimeout bounds the wait for the broker to confirm one copied message.
const confirmTimeout = 15 * time.Second

// moveFailure is the generic, leak-free message for any AMQP failure.
const moveFailure = "moving a message between queues failed"

// DialMover connects to a broker's AMQP listener on one virtual host.
//
// SECURITY: the credentials go into the connection only; a dial error is replaced by a fixed
// phrase, because its text can carry the URI.
func DialMover(host string, port int32, vhost, username, password string) (Mover, error) {
	conn, err := amqp.DialConfig(moverURI(host, port, vhost, username, password), amqp.Config{Dial: amqp.DefaultDial(defaultConnectTimeout)})
	if err != nil {
		return nil, &Error{Message: "connecting to the broker over AMQP failed", Retryable: true}
	}
	return &amqpMover{conn: conn}, nil
}

// moverURI is the AMQP URI of one vhost, with the vhost encoded exactly once ("/" as %2F).
func moverURI(host string, port int32, vhost, username, password string) string {
	return amqp.URI{Scheme: "amqp", Host: host, Port: int(port), Username: username, Password: password, Vhost: vhost}.String()
}

// Move implements Mover on a fresh channel in confirm mode, closed when the move returns.
func (m *amqpMover) Move(ctx context.Context, from, to string, limit int) (bool, error) {
	ch, err := m.conn.Channel()
	if err != nil {
		return false, &Error{Message: moveFailure, Retryable: true}
	}
	defer func() { _ = ch.Close() }()
	if err := ch.Confirm(false); err != nil {
		return false, &Error{Message: moveFailure, Retryable: true}
	}
	confirms := ch.NotifyPublish(make(chan amqp.Confirmation, 1))
	returns := ch.NotifyReturn(make(chan amqp.Return, 1))
	return moveMessages(ctx, ch, confirms, returns, from, to, limit)
}

// Close implements Mover.
func (m *amqpMover) Close() error {
	return m.conn.Close()
}

// moveMessages moves up to limit deliveries and reports whether the source is empty.
func moveMessages(ctx context.Context, ch moveChannel, confirms <-chan amqp.Confirmation, returns <-chan amqp.Return,
	from, to string, limit int) (bool, error) {
	for range limit {
		d, ok, err := ch.Get(from, false)
		if err != nil {
			var amqpErr *amqp.Error
			if errors.As(err, &amqpErr) && amqpErr.Code == amqp.NotFound {
				return true, nil
			}
			return false, &Error{Message: moveFailure, Retryable: true}
		}
		if !ok {
			return true, nil
		}
		if err := moveOne(ctx, ch, confirms, returns, d, to); err != nil {
			return false, err
		}
	}
	return false, nil
}

// moveOne publishes a copy of one delivery to queue to and acknowledges the delivery only once the
// broker has confirmed a routed copy; otherwise the delivery goes back to its queue.
func moveOne(ctx context.Context, ch moveChannel, confirms <-chan amqp.Confirmation, returns <-chan amqp.Return,
	d amqp.Delivery, to string) error {
	if err := ch.PublishWithContext(ctx, "", to, true, false, copyOf(d)); err != nil {
		_ = d.Nack(false, true)
		return &Error{Message: moveFailure, Retryable: true}
	}
	select {
	case c := <-confirms:
		select {
		case <-returns:
			_ = d.Nack(false, true)
			return &Error{Message: "a moved message had no queue to go to", Retryable: true}
		default:
		}
		if !c.Ack {
			_ = d.Nack(false, true)
			return &Error{Message: moveFailure, Retryable: true}
		}
	case <-time.After(confirmTimeout):
		_ = d.Nack(false, true)
		return &Error{Message: moveFailure, Retryable: true}
	case <-ctx.Done():
		_ = d.Nack(false, true)
		return ctx.Err()
	}
	if err := d.Ack(false); err != nil {
		return &Error{Message: moveFailure, Retryable: true}
	}
	return nil
}

// copyOf is a delivery as a new publishing, without its validated user-id: the broker checks it
// against the publishing user, so the operator's copy cannot carry another user's.
func copyOf(d amqp.Delivery) amqp.Publishing {
	return amqp.Publishing{
		Headers: d.Headers, ContentType: d.ContentType, ContentEncoding: d.ContentEncoding,
		DeliveryMode: d.DeliveryMode, Priority: d.Priority, CorrelationId: d.CorrelationId, ReplyTo: d.ReplyTo,
		Expiration: d.Expiration, MessageId: d.MessageId, Timestamp: d.Timestamp, Type: d.Type, AppId: d.AppId,
		Body: d.Body,
	}
}
