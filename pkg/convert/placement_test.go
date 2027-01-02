/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// placementYAML is the three placement keys of one component, as the charts take them.
const placementYAML = `
  nodeSelector: {disktype: ssd}
  tolerations:
  - {key: dedicated, operator: Equal, value: ilm, effect: NoExecute, tolerationSeconds: 300}
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
        - matchExpressions:
          - {key: zone, operator: In, values: [a, b]}
`

// TestConvert_MapsPlacement proves that each component with placement fields in the Platform gets the three keys of its
// own block, and no other component does.
func TestConvert_MapsPlacement(t *testing.T) {
	seconds := int64(300)
	want := otilmv1alpha1.ComponentSpec{
		NodeSelector: map[string]string{"disktype": "ssd"},
		Tolerations: []corev1.Toleration{{
			Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "ilm",
			Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds,
		}},
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
					{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a", "b"}},
				}}},
			},
		}},
	}
	components := map[string]func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec{
		"core":        func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.Core.ComponentSpec },
		"apiGateway":  func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.Gateway.ComponentSpec },
		"authService": func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.Auth.ComponentSpec },
		"authOpaPolicies": func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec {
			return &s.AuthOpaPolicies.ComponentSpec
		},
		"schedulerService": func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.Scheduler.ComponentSpec },
		"feAdministrator": func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec {
			return &s.FeAdministrator.ComponentSpec
		},
		"mcpServer": func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.MCP.ComponentSpec },
	}
	for key, component := range components {
		t.Run(key, func(t *testing.T) {
			got := Convert(decode(t, key+":"+placementYAML), "ilm", testNamespace)
			assert.Equal(t, want, *component(&got.Platform.Spec))
			assert.Empty(t, got.unmapped)

			*component(&got.Platform.Spec) = otilmv1alpha1.ComponentSpec{}
			assert.Equal(t, Convert(vals{}, "ilm", testNamespace).Platform, got.Platform, "nothing else changes")
		})
	}
}

// TestConvert_ReportsPlacementWithoutAField pins that a component whose placement the Platform cannot hold, and the
// top-level keys of the chart's own jobs, are reported key by key and change nothing.
func TestConvert_ReportsPlacementWithoutAField(t *testing.T) {
	t.Run("the pooler stays on", func(t *testing.T) {
		got := Convert(decode(t, "pgBouncer:"+placementYAML), "ilm", testNamespace)
		assert.Contains(t, unmappedLine(t, got, "pgBouncer.affinity"), "managed: true")
	})

	for _, key := range []string{"messagingService", "keycloakInternal", "pgBouncer", "provisioningRabbitMq"} {
		t.Run(key, func(t *testing.T) {
			got := Convert(decode(t, key+":"+placementYAML), "ilm", testNamespace)
			for _, name := range []string{"nodeSelector", "tolerations", "affinity"} {
				assert.Contains(t, unmappedLine(t, got, key+"."+name), "set it by hand")
			}
			assert.Equal(t, Convert(vals{}, "ilm", testNamespace).Platform, got.Platform)
		})
	}

	t.Run("the jobs of the chart", func(t *testing.T) {
		got := Convert(decode(t, `{nodeSelector: {disktype: ssd}, tolerations: [{operator: Exists}], affinity: {nodeAffinity: {}}}`),
			"ilm", testNamespace)
		require.Len(t, got.unmapped, 3)
		for _, name := range []string{"nodeSelector", "tolerations", "affinity"} {
			assert.Contains(t, unmappedLine(t, got, name), "jobs of the chart")
		}
		assert.Equal(t, Convert(vals{}, "ilm", testNamespace).Platform, got.Platform)
	})
}

// TestConvert_ReportsInvalidPlacement pins that a placement value the field cannot hold as written is reported by its
// path, without the value, and is not copied in part.
func TestConvert_ReportsInvalidPlacement(t *testing.T) {
	tests := []struct {
		name, values, path string
	}{
		{name: "a template instead of a block", values: `authService: {nodeSelector: "{{ .Values.dropped }}"}`, path: "authService.nodeSelector"},
		{name: "a block instead of a list", values: `core: {tolerations: {key: dropped}}`, path: "core.tolerations"},
		{name: "a misspelled field", values: `mcpServer: {affinity: {nodeAffinty: {dropped: 1}}}`, path: "mcpServer.affinity"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Convert(decode(t, tt.values), "ilm", testNamespace)
			line := unmappedLine(t, got, tt.path)
			assert.Equal(t, []string{line}, got.unmapped)
			assert.NotContains(t, line, "dropped")
			assert.Equal(t, Convert(vals{}, "ilm", testNamespace).Platform, got.Platform)
		})
	}
}

// TestConvert_ReportsTheDemoSwitch pins that the chart's demo identity is reported when it is on, in both layouts, and
// that no certificate reaches the output.
func TestConvert_ReportsTheDemoSwitch(t *testing.T) {
	for path, doc := range map[string]string{
		"core.demo.enabled": `core: {demo: {enabled: true}, registerAdmin: {enabled: true}}`,
		"demo.enabled":      `{demo: {enabled: true}, registerAdmin: {enabled: true}}`,
	} {
		t.Run(path, func(t *testing.T) {
			got := Convert(decode(t, doc), "ilm", testNamespace)
			line := unmappedLine(t, got, path)
			assert.Contains(t, line, "no demo identity")
			assert.Equal(t, []string{line}, got.unmapped)

			rendered, err := got.Render()
			require.NoError(t, err)
			assert.NotContains(t, rendered, "BEGIN CERTIFICATE")
			assert.Empty(t, got.Platform.Spec.Common.TrustedCertificates.SecretRef)
		})
	}

	for path, doc := range map[string]string{"core.demo.enable": `core: {demo: {enable: true}}`, "demo": `demo: true`} {
		got := Convert(decode(t, doc), "ilm", testNamespace)
		assert.Equal(t, []string{unmappedLine(t, got, path)}, got.unmapped, "a value that is not the switch is reported too")
	}

	for _, doc := range []string{`core: {demo: {enabled: false}}`, `demo: {enabled: false}`} {
		got := Convert(decode(t, doc), "ilm", testNamespace)
		assert.Empty(t, got.unmapped, "a switch that is off needs no report: %s", doc)
	}
}

// TestConvert_ReportsATrustListOfCoreAlone pins that global.trusted.platformSecret: false is reported only where the
// chart gives the certificates to Core alone, which the operator cannot do.
func TestConvert_ReportsATrustListOfCoreAlone(t *testing.T) {
	const path = "global.trusted.platformSecret"
	for name, doc := range map[string]string{
		"certificates of Core":    `{global: {trusted: {platformSecret: false}}, core: {trusted: {certificates: PEM}}}`,
		"generated administrator": `{global: {trusted: {platformSecret: false}}, core: {registerAdmin: {source: generated}}}`,
		"null takes the default":  `{global: {trusted: {platformSecret: null}}, core: {trusted: {certificates: PEM}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := Convert(decode(t, doc), "ilm", testNamespace)
			assert.Equal(t, []string{unmappedLine(t, got, path)}, got.unmapped)
			assert.Equal(t, DefaultTrustedCASecretName, got.Platform.Spec.Common.TrustedCertificates.SecretRef)
		})
	}

	for name, doc := range map[string]string{
		"switch on":           `{global: {trusted: {platformSecret: true}}, core: {trusted: {certificates: PEM}}}`,
		"switch missing":      `core: {trusted: {certificates: PEM}}`,
		"global certificates": `{global: {trusted: {platformSecret: false, certificates: PEM}}, core: {trusted: {certificates: PEM}}}`,
		"no certificates":     `global: {trusted: {platformSecret: false}}`,
		"global placeholder":  `global: {trusted: {platformSecret: false, certificates: ""}}`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, Convert(decode(t, doc), "ilm", testNamespace).unmapped)
		})
	}
}
