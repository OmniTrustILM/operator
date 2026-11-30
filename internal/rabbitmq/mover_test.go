/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package rabbitmq

import (
	"context"
	"errors"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// acks records how each delivery was settled.
type acks struct {
	acked, requeued []uint64
}

func (a *acks) Ack(tag uint64, _ bool) error { a.acked = append(a.acked, tag); return nil }
func (a *acks) Nack(tag uint64, _, requeue bool) error {
	if requeue {
		a.requeued = append(a.requeued, tag)
	}
	return nil
}
func (a *acks) Reject(tag uint64, requeue bool) error { return a.Nack(tag, false, requeue) }

// fakeChannel serves queued deliveries and answers each publish with a scripted outcome.
type fakeChannel struct {
	deliveries []amqp.Delivery
	getErr     error
	publishErr error
	// outcome is what the broker does with a copy: "confirm", "return" or "nack".
	outcome   string
	confirms  chan amqp.Confirmation
	returns   chan amqp.Return
	published []amqp.Publishing
	routedTo  []string
}

func newFakeChannel(outcome string, acker *acks, payloads ...string) *fakeChannel {
	f := &fakeChannel{outcome: outcome, confirms: make(chan amqp.Confirmation, 1), returns: make(chan amqp.Return, 1)}
	for i, p := range payloads {
		f.deliveries = append(f.deliveries, amqp.Delivery{Acknowledger: acker, DeliveryTag: uint64(i + 1),
			Body: []byte(p), UserId: "core", Headers: amqp.Table{"h": "v"}, DeliveryMode: amqp.Persistent})
	}
	return f
}

func (f *fakeChannel) Get(string, bool) (amqp.Delivery, bool, error) {
	if f.getErr != nil {
		return amqp.Delivery{}, false, f.getErr
	}
	if len(f.deliveries) == 0 {
		return amqp.Delivery{}, false, nil
	}
	d := f.deliveries[0]
	f.deliveries = f.deliveries[1:]
	return d, true, nil
}

func (f *fakeChannel) PublishWithContext(_ context.Context, _, key string, _, _ bool, msg amqp.Publishing) error {
	if f.publishErr != nil {
		return f.publishErr
	}
	f.published = append(f.published, msg)
	f.routedTo = append(f.routedTo, key)
	switch f.outcome {
	case "return":
		f.returns <- amqp.Return{}
		f.confirms <- amqp.Confirmation{Ack: true}
	case "nack":
		f.confirms <- amqp.Confirmation{Ack: false}
	default:
		f.confirms <- amqp.Confirmation{Ack: true}
	}
	return nil
}

func move(f *fakeChannel, limit int) (bool, error) {
	return moveMessages(context.Background(), f, f.confirms, f.returns, "from", "to", limit)
}

// TestMoveAcknowledgesOnlyConfirmedCopies: each delivery is acknowledged after its copy is
// confirmed, and the copy keeps everything but the validated user-id.
func TestMoveAcknowledgesOnlyConfirmedCopies(t *testing.T) {
	a := &acks{}
	f := newFakeChannel("confirm", a, "one", "two")

	empty, err := move(f, 10)
	require.NoError(t, err)
	assert.True(t, empty)
	assert.Equal(t, []uint64{1, 2}, a.acked)
	assert.Equal(t, []string{"to", "to"}, f.routedTo)
	assert.Equal(t, "one", string(f.published[0].Body))
	assert.Empty(t, f.published[0].UserId)
	assert.Equal(t, amqp.Table{"h": "v"}, f.published[0].Headers)
	assert.Equal(t, amqp.Persistent, f.published[0].DeliveryMode)
}

// TestMoveStopsAtTheLimit: a long queue is moved across several calls.
func TestMoveStopsAtTheLimit(t *testing.T) {
	a := &acks{}
	empty, err := move(newFakeChannel("confirm", a, "one", "two"), 1)
	require.NoError(t, err)
	assert.False(t, empty)
	assert.Equal(t, []uint64{1}, a.acked)
}

// TestMoveRequeuesWhatWasNotCopied: an unrouted, refused or failed copy puts the delivery back.
func TestMoveRequeuesWhatWasNotCopied(t *testing.T) {
	for _, outcome := range []string{"return", "nack"} {
		t.Run(outcome, func(t *testing.T) {
			a := &acks{}
			_, err := move(newFakeChannel(outcome, a, "one"), 10)
			require.Error(t, err)
			assert.Empty(t, a.acked)
			assert.Equal(t, []uint64{1}, a.requeued)
		})
	}
	t.Run("publish fails", func(t *testing.T) {
		a := &acks{}
		f := newFakeChannel("confirm", a, "one")
		f.publishErr = errors.New("closed")
		_, err := move(f, 10)
		require.Error(t, err)
		assert.Equal(t, []uint64{1}, a.requeued)
	})
}

// TestMoveTreatsAMissingQueueAsEmpty and surfaces any other read failure.
func TestMoveTreatsAMissingQueueAsEmpty(t *testing.T) {
	f := newFakeChannel("confirm", &acks{})
	f.getErr = &amqp.Error{Code: amqp.NotFound, Reason: "NOT_FOUND"}
	empty, err := move(f, 10)
	require.NoError(t, err)
	assert.True(t, empty)

	f.getErr = errors.New("channel closed")
	_, err = move(f, 10)
	assert.Error(t, err)
}

// TestDialMoverHidesTheURI: a failed dial names no host and no credential.
func TestDialMoverHidesTheURI(t *testing.T) {
	_, err := DialMover("127.0.0.1", 1, "/", testUser, testPassword)
	require.Error(t, err)
	for _, secret := range []string{"127.0.0.1", testUser, testPassword} {
		assert.NotContains(t, err.Error(), secret)
	}
}

// TestMoverURIEncodesTheVhostOnce: every vhost, the default "/" included, parses back unchanged.
func TestMoverURIEncodesTheVhostOnce(t *testing.T) {
	for _, vhost := range []string{"/", "ilm", "a/b"} {
		uri := moverURI("broker.ns.svc", 5672, vhost, "u", "p")
		parsed, err := amqp.ParseURI(uri)
		require.NoError(t, err)
		assert.Equal(t, vhost, parsed.Vhost, uri)
	}
}
