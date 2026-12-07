/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
	"github.com/OmniTrustILM/operator/pkg/bom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

const (
	testServiceBusHost = "ns.servicebus.windows.net"
	testServiceBusURL  = "amqps://ns.servicebus.windows.net:5671"
)

func serviceBusPlatform() *otilmv1alpha1.Platform {
	p := basePlatform()
	p.Spec.Messaging.BrokerType = brokerTypeServiceBus
	p.Spec.Messaging.Host = testServiceBusHost
	p.Spec.Messaging.Port = 5671
	return p
}

func entraIDPlatform() *otilmv1alpha1.Platform {
	p := serviceBusPlatform()
	p.Spec.Messaging.Authentication = authenticationEntraID
	p.Spec.Messaging.Credentials = nil
	return p
}

func brokerComponents(p *otilmv1alpha1.Platform) map[string]common.Component {
	return map[string]common.Component{"core": ResolveCore(p), "scheduler": ResolveScheduler(p)}
}

func TestServiceBusRendersBrokerTypeAndURL(t *testing.T) {
	w := bom.Wiring()
	for name, c := range brokerComponents(serviceBusPlatform()) {
		typ, ok := envValue(c.Env, w.BrokerTypeEnv)
		require.Truef(t, ok, "%s: %s", name, w.BrokerTypeEnv)
		assert.Equalf(t, "SERVICEBUS", typ, "%s", name)
		url, ok := envValue(c.Env, w.BrokerURLEnv)
		require.Truef(t, ok, "%s: %s", name, w.BrokerURLEnv)
		assert.Equalf(t, testServiceBusURL, url, "%s", name)
		_, ok = secretEnvFor(c.SecretEnv, w.MessagingCred.UsernameEnv)
		assert.Truef(t, ok, "%s: SAS credentials stay secret-backed", name)
	}
}

func TestRabbitMQRendersNoServiceBusEnv(t *testing.T) {
	w := bom.Wiring()
	assert.Equal(t, "BROKER_TYPE", w.BrokerTypeEnv, "guards against silent wiring-profile drift")
	assert.Equal(t, "BROKER_URL", w.BrokerURLEnv, "guards against silent wiring-profile drift")
	for name, c := range brokerComponents(basePlatform()) {
		_, ok := envValue(c.Env, w.BrokerTypeEnv)
		assert.Falsef(t, ok, "%s", name)
		_, ok = envValue(c.Env, w.BrokerURLEnv)
		assert.Falsef(t, ok, "%s", name)
	}
}

func withTimeQualityMonitor(p *otilmv1alpha1.Platform) *otilmv1alpha1.Platform {
	p.Spec.Core.TimeQualityMonitor = &otilmv1alpha1.TimeQualityMonitorSpec{
		Enabled:     true,
		Credentials: &otilmv1alpha1.CredentialsRef{SecretRef: testTQMonitorSecretRef},
	}
	return p
}

func sidecarEnv(p *otilmv1alpha1.Platform) map[string]corev1.EnvVar {
	env := map[string]corev1.EnvVar{}
	for _, e := range timeQualityMonitorSidecar(p).Env {
		env[e.Name] = e
	}
	return env
}

func TestServiceBusReachesTheTimeQualityMonitor(t *testing.T) {
	w := bom.Wiring()
	for name, p := range map[string]*otilmv1alpha1.Platform{"sas": serviceBusPlatform(), "entraId": entraIDPlatform()} {
		withTimeQualityMonitor(p)
		// A failover URL is for Core's Java client; the monitor's client takes the plain one.
		p.Spec.Core.Env = append(p.Spec.Core.Env,
			otilmv1alpha1.EnvVar{Name: w.BrokerURLEnv, Value: "failover:(amqps://other:5671)"})
		env := sidecarEnv(p)
		assert.Equalf(t, "SERVICEBUS", env[w.BrokerTypeEnv].Value, "%s", name)
		assert.Equalf(t, testServiceBusURL, env[w.BrokerURLEnv].Value, "%s", name)
	}
	env := sidecarEnv(withTimeQualityMonitor(serviceBusPlatform()))
	require.NotNil(t, env[w.MessagingCred.UsernameEnv].ValueFrom)
	assert.Equal(t, testTQMonitorSecretRef, env[w.MessagingCred.UsernameEnv].ValueFrom.SecretKeyRef.Name,
		"with SAS the monitor keeps its own credentials")
	env = sidecarEnv(withTimeQualityMonitor(basePlatform()))
	assert.NotContains(t, env, w.BrokerTypeEnv)
	assert.NotContains(t, env, w.BrokerURLEnv)
}

func TestEntraIDMonitorRendersNoBrokerCredentials(t *testing.T) {
	w := bom.Wiring()
	p := withTimeQualityMonitor(entraIDPlatform())
	env := sidecarEnv(p)
	assert.NotContains(t, env, w.MessagingCred.UsernameEnv, "credentials set under Entra ID are ignored")
	assert.NotContains(t, env, w.MessagingCred.PasswordEnv)
	assert.Empty(t, TimeQualityMonitorCredentialsSecretName(p), "nothing to watch")
}

func TestMonitorEnvAndKeyedRefsWinOverRenderedVariables(t *testing.T) {
	w := bom.Wiring()
	const customURL = "amqps://other.servicebus.windows.net:5671"
	clientSecretVar, clientIDVar := "BROKER_AZURE_CLIENT_SECRET", "BROKER_AZURE_CLIENT_ID"
	p := entraIDPlatform()
	p.Spec.AdditionalEnv = []otilmv1alpha1.EnvVar{{Name: "OTEL_SDK_DISABLED", Value: "true"}}
	p.Spec.Core.Env = []otilmv1alpha1.EnvVar{{Name: "BROKER_AZURE_TENANT_ID", Value: "core-tenant"}}
	p.Spec.Core.TimeQualityMonitor = &otilmv1alpha1.TimeQualityMonitorSpec{
		Enabled: true,
		Env: []otilmv1alpha1.EnvVar{
			{Name: "BROKER_AZURE_CREDENTIAL_TYPE", Value: "client-secret"},
			{Name: w.BrokerURLEnv, Value: customURL},
			{Name: clientIDVar, Value: "inline"},
		},
		SecretRefs: []otilmv1alpha1.SecretRef{
			{Name: "tq-entra", Type: otilmv1alpha1.RefTypeEnv,
				Keys: []otilmv1alpha1.RefKeyMapping{{SecretKey: "client-secret", EnvVar: &clientSecretVar}}},
			{Name: "tq-extra", Type: otilmv1alpha1.RefTypeEnv},
		},
		ConfigMapRefs: []otilmv1alpha1.ConfigMapRef{
			{Name: "tq-ids", Type: otilmv1alpha1.RefTypeEnv,
				Keys: []otilmv1alpha1.ConfigMapKeyMapping{{ConfigMapKey: "client-id", EnvVar: &clientIDVar}}},
		},
	}
	c := timeQualityMonitorSidecar(p)

	seen := map[string]int{}
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		seen[e.Name]++
		env[e.Name] = e
	}
	for name, n := range seen {
		assert.Equalf(t, 1, n, "%s renders once: a server-side apply rejects a duplicate", name)
	}
	assert.Equal(t, customURL, env[w.BrokerURLEnv].Value, "the sidecar's own env wins")
	assert.Equal(t, "client-secret", env["BROKER_AZURE_CREDENTIAL_TYPE"].Value)
	require.NotNil(t, env[clientSecretVar].ValueFrom)
	assert.Equal(t, "tq-entra", env[clientSecretVar].ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "client-secret", env[clientSecretVar].ValueFrom.SecretKeyRef.Key)
	require.NotNil(t, env[clientIDVar].ValueFrom, "a keyed ref wins over inline env, as on a component")
	assert.Equal(t, "tq-ids", env[clientIDVar].ValueFrom.ConfigMapKeyRef.Name)
	require.Len(t, c.EnvFrom, 1)
	assert.Equal(t, "tq-extra", c.EnvFrom[0].SecretRef.Name)
	assert.NotContains(t, env, "OTEL_SDK_DISABLED", "spec.additionalEnv does not reach the sidecar")
	assert.NotContains(t, env, "BROKER_AZURE_TENANT_ID", "Core's env does not reach the sidecar")
}

func TestUnsetPortDefaultsByBrokerType(t *testing.T) {
	sb := serviceBusPlatform()
	sb.Spec.Messaging.Port = 0
	assert.Equal(t, int32(5671), ResolveMessagingConnection(sb).Port)
	url, _ := envValue(ResolveCore(sb).Env, bom.Wiring().BrokerURLEnv)
	assert.Equal(t, testServiceBusURL, url)
	assert.Equal(t, "5671", BuildMessagingConfigMap(sb).Data[bom.Wiring().MessagingPortKey])

	rmq := basePlatform()
	rmq.Spec.Messaging.Port = 0
	assert.Equal(t, int32(5672), ResolveMessagingConnection(rmq).Port)

	explicit := serviceBusPlatform()
	explicit.Spec.Messaging.Port = 5672
	assert.Equal(t, int32(5672), ResolveMessagingConnection(explicit).Port, "a set port is kept")
}

func TestEntraIDRendersNoBrokerCredentials(t *testing.T) {
	w := bom.Wiring()
	for _, withCredentials := range []bool{false, true} {
		p := entraIDPlatform()
		if withCredentials {
			p.Spec.Messaging.Credentials = &otilmv1alpha1.CredentialsRef{SecretRef: testMQCreds}
		}
		assert.Empty(t, ResolveMessagingConnection(p).CredentialsSecretName)
		for name, c := range brokerComponents(p) {
			for _, env := range []string{w.MessagingCred.UsernameEnv, w.MessagingCred.PasswordEnv} {
				_, ok := secretEnvFor(c.SecretEnv, env)
				assert.Falsef(t, ok, "%s renders %s (credentials set: %v)", name, env, withCredentials)
			}
			typ, _ := envValue(c.Env, w.BrokerTypeEnv)
			assert.Equalf(t, "SERVICEBUS", typ, "%s", name)
		}
	}
}

func TestServiceBusEnvFollowsTheBundle(t *testing.T) {
	for _, v := range bom.AllVersions() {
		p := serviceBusPlatform()
		p.Spec.Version = v
		b, ok := bom.BundleFor(v)
		require.Truef(t, ok, "bundle %s", v)
		for name, c := range brokerComponents(p) {
			_, ok := envValue(c.Env, "BROKER_TYPE")
			_, urlOK := envValue(c.Env, "BROKER_URL")
			want := b.Wiring.BrokerTypeEnv != ""
			assert.Equalf(t, want, ok, "%s on %s", name, v)
			assert.Equalf(t, want, urlOK, "%s on %s", name, v)
		}
	}
	b, _ := bom.BundleFor("2.17.0")
	assert.Empty(t, b.Wiring.BrokerTypeEnv, "Core 2.17.0 has no broker type")
	b, _ = bom.BundleFor("2.18.0")
	assert.NotEmpty(t, b.Wiring.BrokerTypeEnv, "Core 2.18.0 and scheduler 1.1.0 read the broker type")
}

func TestManagedMessagingRendersNoServiceBusEnv(t *testing.T) {
	p := basePlatform()
	p.Spec.Messaging = otilmv1alpha1.MessagingSpec{
		Mode: "managed", BrokerType: brokerTypeServiceBus,
		Managed: &otilmv1alpha1.ManagedMessagingSpec{Replicas: 1},
	}
	for name, c := range brokerComponents(p) {
		_, ok := envValue(c.Env, bom.Wiring().BrokerTypeEnv)
		assert.Falsef(t, ok, "%s", name)
	}
}

func TestUserEnvOverridesTheRenderedBrokerURL(t *testing.T) {
	const custom = "failover:(amqps://ns.servicebus.windows.net:5671)?failover.maxReconnectAttempts=5"
	p := serviceBusPlatform()
	p.Spec.Core.Env = []otilmv1alpha1.EnvVar{{Name: "BROKER_URL", Value: custom}}
	values := envValuesByWorkload(RenderPlatformBase(p, ""), "BROKER_URL")
	assert.Equal(t, []string{custom}, values["core"], "the user's value replaces the operator's")
	assert.Equal(t, []string{testServiceBusURL}, values["scheduler"])
}
