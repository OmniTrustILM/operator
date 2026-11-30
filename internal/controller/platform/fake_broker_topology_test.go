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
func (f *fakeBrokerAdmin) DeclareQueue(context.Context, string, string, map[string]any) error {
	return nil
}
func (f *fakeBrokerAdmin) DeleteQueue(context.Context, string, string, bool) error { return nil }
