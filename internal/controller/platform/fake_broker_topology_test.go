/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"context"

	"github.com/OmniTrustILM/operator/internal/rabbitmq"
)

// The drain and cleanup fake never converts queues: its topology writes are inert. The queue
// conversion is tested against memBroker instead.

func (f *fakeBrokerAdmin) QueueBindings(context.Context, string, string) ([]rabbitmq.Binding, error) {
	return nil, nil
}
func (f *fakeBrokerAdmin) CreateBinding(context.Context, string, rabbitmq.Binding) error { return nil }
func (f *fakeBrokerAdmin) DeleteBinding(context.Context, string, rabbitmq.Binding) error { return nil }
func (f *fakeBrokerAdmin) DeclareExchange(context.Context, string, string, string) error { return nil }
func (f *fakeBrokerAdmin) DeleteExchange(context.Context, string, string) error          { return nil }
func (f *fakeBrokerAdmin) DeclareQueue(context.Context, string, string, map[string]any) error {
	return nil
}
func (f *fakeBrokerAdmin) DeleteQueue(context.Context, string, string, bool) error { return nil }
func (f *fakeBrokerAdmin) PutPolicy(context.Context, string, string, rabbitmq.Policy) error {
	return nil
}
func (f *fakeBrokerAdmin) DeletePolicy(context.Context, string, string) error { return nil }
func (f *fakeBrokerAdmin) PeekMessage(context.Context, string, string) (*rabbitmq.Message, error) {
	return nil, nil
}
func (f *fakeBrokerAdmin) DropMessage(context.Context, string, string) error { return nil }
func (f *fakeBrokerAdmin) Publish(context.Context, string, string, rabbitmq.Message) (bool, error) {
	return true, nil
}
