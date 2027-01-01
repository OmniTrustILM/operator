/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

// The directories of the values files in the two layouts: a file in one has a twin of the same name in the other.
const (
	oldLayoutDir = "testdata/layout/old"
	newLayoutDir = "testdata/layout/new"
)

// layoutFiles returns the names of the values files in dir, sorted.
func layoutFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// decodeFile decodes the values file name in dir.
func decodeFile(t *testing.T, dir, name string) vals {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return decode(t, string(doc))
}

// TestConvert_BothLayoutsGiveTheSameResult proves that values with Core's keys at the top level and the same values with
// them under core and global convert to the same Platform with the same findings.
func TestConvert_BothLayoutsGiveTheSameResult(t *testing.T) {
	names := layoutFiles(t, oldLayoutDir)
	require.NotEmpty(t, names)
	require.Equal(t, names, layoutFiles(t, newLayoutDir), "every file has a twin in the other layout")

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			oldValues, newValues := decodeFile(t, oldLayoutDir, name), decodeFile(t, newLayoutDir, name)
			require.NotEqual(t, oldValues, newValues, "the twin must use the other layout")

			want := Convert(oldValues, "ilm", testNamespace)
			got := Convert(newValues, "ilm", testNamespace)

			assert.Equal(t, want.Platform, got.Platform)
			assert.Equal(t, want.secretTODOs, got.secretTODOs)
			assert.Equal(t, want.unmapped, got.unmapped)
			assert.Equal(t, want.customization, got.customization)

			wantText, err := want.Render()
			require.NoError(t, err)
			gotText, err := got.Render()
			require.NoError(t, err)
			assert.Equal(t, wantText, gotText)
		})
	}
}

// TestConvert_KeySetInBothLayouts pins what happens to a key the values set in both places: the blocks are merged, and
// at a value that differs the new place wins and the report names both paths.
func TestConvert_KeySetInBothLayouts(t *testing.T) {
	tests := []struct {
		name   string
		values string
		// want is the same configuration in the old layout, which the conversion must match.
		want string
		// findings are the report lines the values add to those of want.
		findings []string
	}{
		{
			name:     "a different value inside a block",
			values:   `{image: {name: core, tag: "1"}, core: {image: {tag: "2"}}}`,
			want:     `{image: {name: core, tag: "2"}}`,
			findings: []string{"image.tag is set both at the top level and as core.image.tag with different values; core.image.tag is used"},
		},
		{
			name:     "a block and a scalar",
			values:   `{logging: INFO, core: {logging: {level: DEBUG}}}`,
			want:     `{logging: {level: DEBUG}}`,
			findings: []string{"logging is set both at the top level and as core.logging with different values; core.logging is used"},
		},
		{
			name:     "a different value under global",
			values:   `{auth: {header: {certificate: X-OLD}}, global: {auth: {header: {certificate: X-NEW}}}}`,
			want:     `{auth: {header: {certificate: X-NEW}}}`,
			findings: []string{"auth.header.certificate is set both at the top level and as global.auth.header.certificate with different values; global.auth.header.certificate is used"},
		},
		{
			name:     "a scalar where the old layout has a block",
			values:   `{auth: legacy, global: {auth: {header: {certificate: X-NEW}}}}`,
			want:     `{auth: {header: {certificate: X-NEW}}}`,
			findings: []string{"auth is set at the top level to a value that is not a block; global.auth.header.certificate replaces it"},
		},
		{
			name:   "an equal paired name",
			values: `{nameOverride: ilm, core: {nameOverride: ilm}}`,
			want:   `{nameOverride: ilm}`,
		},
		{
			name:   "an equal block",
			values: `{image: {tag: "1", pullSecrets: [a]}, core: {image: {tag: "1", pullSecrets: [a]}}}`,
			want:   `{image: {tag: "1", pullSecrets: [a]}}`,
		},
		{
			name:   "different keys of one block",
			values: `{logging: {level: DEBUG}, core: {logging: {format: ecs}}}`,
			want:   `{logging: {level: DEBUG, format: ecs}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Convert(decode(t, tt.values), "ilm", testNamespace)
			want := Convert(decode(t, tt.want), "ilm", testNamespace)

			assert.Equal(t, want.Platform, got.Platform)
			assert.Equal(t, want.unmapped, got.unmapped)
			assert.ElementsMatch(t, append(tt.findings, want.customization...), got.customization)
		})
	}
}

// TestNormalizeLayout pins the shape the rest of the conversion reads: the old layout, without the copies of other
// values and without the blocks that moving the keys leaves empty.
func TestNormalizeLayout(t *testing.T) {
	tests := []struct {
		name   string
		values string
		want   string
	}{
		{name: "the old layout is unchanged", values: `{image: {tag: "1"}, global: {}}`, want: `{image: {tag: "1"}, global: {}}`},
		{name: "a block under core is lifted", values: `{core: {image: {tag: "1"}}}`, want: `{image: {tag: "1"}}`},
		{name: "core.platform is dropped", values: `{core: {platform: {authService: {port: 8081}}}}`, want: `{}`},
		{name: "unknown keys stay under core", values: `{core: {javaOpts: -Xmx2g, authService: {replicaCount: 3}}}`,
			want: `{javaOpts: -Xmx2g, core: {authService: {replicaCount: 3}}}`},
		{name: "a core that is not a map stays", values: `{core: "2.22.0"}`, want: `{core: "2.22.0"}`},
		{name: "the emptied provisioning block is pruned", values: `{global: {hostName: h, provisioning: {rabbitMq: {enabled: true}}}}`,
			want: `{global: {hostName: h}, provisioningRabbitMq: {enabled: true}}`},
		{name: "the other provisioning keys survive", values: `{global: {provisioning: {apiUrl: u, rabbitMq: {enabled: true}}}}`,
			want: `{global: {provisioning: {apiUrl: u}}, provisioningRabbitMq: {enabled: true}}`},
		{name: "an empty RabbitMQ security block is dropped", values: `{global: {provisioning: {rabbitMq: {enabled: true, security: {}}}}}`,
			want: `{provisioningRabbitMq: {enabled: true}}`},
		{name: "the copy of the RabbitMQ security toggle is dropped", values: `{global: {provisioning: {rabbitMq: {security: {enabled: true}}}}}`,
			want: `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, findings := normalizeLayout(decode(t, tt.values))
			assert.Equal(t, decode(t, tt.want), got)
			assert.Empty(t, findings)
		})
	}
}

// TestConvert_ProvisioningRabbitMqAloneCreatesNoProvisioning proves that the RabbitMQ toggle under global.provisioning
// does not turn on spec.provisioning, which the chart's remote-proxy provisioning values do.
func TestConvert_ProvisioningRabbitMqAloneCreatesNoProvisioning(t *testing.T) {
	for _, doc := range []string{
		`global: {provisioning: {rabbitMq: {enabled: true}}}`,
		`global: {provisioning: {rabbitMq: {enabled: true, security: {}}}}`,
		`global: {provisioning: {rabbitMq: {}}}`,
	} {
		r := Convert(decode(t, doc), "ilm", testNamespace)
		assert.Nil(t, r.Platform.Spec.Provisioning, doc)
	}
}

// TestConvert_DoesNotChangeItsInput proves that the conversion leaves the caller's values as they were, also where it
// moves and merges keys.
func TestConvert_DoesNotChangeItsInput(t *testing.T) {
	docs := map[string]string{
		"both layouts": `
image: {name: core, tag: "1"}
auth: {header: {certificate: X-OLD}}
core: {image: {tag: "2"}, platform: {authService: {port: 8081}}, unknownKey: 1}
global: {auth: {header: {certificate: X-NEW}}, provisioning: {apiUrl: u, rabbitMq: {enabled: true}}}
`,
	}
	for _, name := range layoutFiles(t, newLayoutDir) {
		doc, err := os.ReadFile(filepath.Join(newLayoutDir, name))
		require.NoError(t, err)
		docs[name] = string(doc)
	}
	for name, doc := range docs {
		t.Run(name, func(t *testing.T) {
			values := decode(t, doc)
			Convert(values, "ilm", testNamespace)
			assert.Equal(t, decode(t, doc), values)
		})
	}
}

// TestConvert_ReportsUnknownCoreKeys pins that what is left under core after its known keys are read is reported by its
// path and changes nothing else in the Platform.
func TestConvert_ReportsUnknownCoreKeys(t *testing.T) {
	tests := []struct {
		name   string
		values string
		want   []string
	}{
		{name: "an unknown key", values: `core: {unknownKey: 1}`, want: []string{"core.unknownKey"}},
		{name: "a key that is another component's block", values: `core: {authService: {replicaCount: 3}}`, want: []string{"core.authService"}},
		{name: "empty values", values: `core: {a: {}, b: [], c: "", d: ~}`},
		{name: "a core that is not a map", values: `core: "2.22.0"`, want: []string{"core"}},
		{name: "an empty core", values: `core: ~`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Convert(decode(t, tt.values), "ilm", testNamespace)
			assert.Equal(t, tt.want, r.unmapped)
			assert.Equal(t, Convert(vals{}, "ilm", testNamespace).Platform, r.Platform)
		})
	}
}

// movedKeysFile is a copy of charts/ilm/moved-keys.yaml of the repository OmniTrustILM/helm-charts, the source of the
// lists in layout.go. To follow a change of the chart, copy the file again and run the tests.
const movedKeysFile = "testdata/moved-keys.yaml"

// TestLayoutLists_EqualTheChartsList proves that the lists of layout.go are the ones of the chart. The paired values
// under core.platform are left out: the converter drops that block as a whole (layoutLeftovers).
func TestLayoutLists_EqualTheChartsList(t *testing.T) {
	doc, err := os.ReadFile(movedKeysFile)
	require.NoError(t, err)
	var chart struct {
		Moved   []struct{ Old, New string }
		Paired  []struct{ Value, Copy string }
		Removed []struct{ Old, Reason string }
		Former  []struct {
			Key   string
			Value interface{}
			When  string
		} `json:"former_defaults"`
	}
	require.NoError(t, yaml.Unmarshal(doc, &chart))

	var moves []keyMove
	for _, row := range chart.Moved {
		moves = append(moves, keyMove{from: row.Old, to: row.New})
	}
	for _, row := range chart.Paired {
		if !strings.HasPrefix(row.Copy, "core.platform.") {
			moves = append(moves, keyMove{from: row.Value, to: row.Copy})
		}
	}
	var removed []removedKey
	for _, row := range chart.Removed {
		removed = append(removed, removedKey{path: row.Old, reason: row.Reason})
	}
	require.NotEmpty(t, moves)
	require.NotEmpty(t, removed)

	assert.ElementsMatch(t, moves, layoutMoves)
	assert.ElementsMatch(t, removed, removedKeys)

	former := vals{}
	for _, row := range chart.Former {
		assert.Equal(t, "ingress.enabled", row.When)
		former[row.Key] = row.Value
	}
	annotations := vals{}
	for key, value := range formerIngressAnnotations {
		annotations[key] = value
	}
	assert.Equal(t, vals{"ingress.class": formerIngressClass, "ingress.annotations": annotations}, former)
}

// TestConvert_FormerIngressDefaults pins that a values file that relied on the chart's old Ingress defaults keeps
// them, above all the request for the client certificate.
func TestConvert_FormerIngressDefaults(t *testing.T) {
	const prefix = "nginx.ingress.kubernetes.io/"
	defaults := map[string]string{
		prefix + "backend-protocol": "HTTP", prefix + "auth-tls-verify-client": "optional",
		prefix + "auth-tls-secret":       testNamespace + "/trusted-certificates",
		prefix + "auth-tls-verify-depth": "3", prefix + "auth-tls-pass-certificate-to-upstream": "true",
		prefix + "proxy-buffer-size": "256k",
	}
	changed := maps.Clone(defaults)
	changed[prefix+"auth-tls-verify-client"] = "on"
	delete(changed, prefix+"proxy-buffer-size")
	with := func(annotations map[string]string, key, value string) map[string]string {
		out := maps.Clone(annotations)
		out[key] = value
		return out
	}
	const changes = `{nginx.ingress.kubernetes.io/auth-tls-verify-client: "on", nginx.ingress.kubernetes.io/proxy-buffer-size: ""}`

	tests := []struct {
		name        string
		ingress     string
		class       string
		annotations map[string]string
		added       []string
	}{
		{name: "nothing set", ingress: `{enabled: true}`, class: "nginx", annotations: defaults, added: []string{"class", "auth-tls-verify-client"}},
		{name: "the class set", ingress: `{enabled: true, class: nginx}`, class: "nginx", annotations: defaults, added: []string{"auth-tls-secret"}},
		{name: "a set annotation stays, an empty one is left out", ingress: `{enabled: true, annotations: ` + changes + `}`,
			class: "nginx", annotations: changed, added: []string{"backend-protocol"}},
		{name: "null annotations took the defaults away", ingress: `{enabled: true, class: nginx, annotations: ~}`, class: "nginx"},
		{name: "a null class took the default away", ingress: `{enabled: true, class: ~, annotations: ~}`},
		{name: "an empty class is the cluster's default class", ingress: `{enabled: true, class: ""}`, annotations: defaults, added: []string{"auth-tls-secret"}},
		{name: "the class in its old annotation", ingress: `{enabled: true, annotations: {kubernetes.io/ingress.class: gce}}`,
			annotations: with(defaults, "kubernetes.io/ingress.class", "gce"), added: []string{"auth-tls-secret"}},
		{name: "an empty old annotation selects no class", ingress: `{enabled: true, annotations: {kubernetes.io/ingress.class: ""}}`,
			class: "nginx", annotations: defaults, added: []string{"class"}},
		{name: "another class", ingress: `{enabled: true, class: nginx-internal}`, class: "nginx-internal", annotations: defaults, added: []string{"auth-tls-secret"}},
		{name: "the template for the namespace", ingress: `{enabled: true, class: traefik, annotations: {a: "{{ .Release.Namespace }}/b"}}`,
			class: "traefik", annotations: with(defaults, "a", testNamespace+"/b"), added: []string{"auth-tls-secret"}},
		{name: "the Ingress off", ingress: `{enabled: false}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Convert(decode(t, "global: {hostName: ilm.example.com}\ningress: "+tt.ingress), "ilm", testNamespace)
			edge := r.Platform.Spec.Edge
			assert.Equal(t, tt.class, ptr.Deref(edge.ClassName, ""))
			assert.Equal(t, tt.annotations, edge.Annotations)

			var note string
			for _, line := range r.customization {
				if strings.HasPrefix(line, "ingress: ") {
					note = line
				}
			}
			assert.Equal(t, len(tt.added) > 0, note != "")
			for _, key := range tt.added {
				assert.Contains(t, note, key)
			}
		})
	}
}

// The chart's Secret with the client CA goes away with the release, so the annotation names the Secret that the
// Platform reads the same CA from. Another Secret stays.
func TestConvert_IngressClientCA(t *testing.T) {
	const annotation = "nginx.ingress.kubernetes.io/auth-tls-secret"
	tests := []struct {
		name, ingress, want string
	}{
		{name: "the former default", ingress: `{enabled: true}`, want: testNamespace + "/" + DefaultTrustedCASecretName},
		{name: "the chart's Secret set by hand", ingress: `{enabled: true, annotations: {` + annotation + `: "{{ .Release.Namespace }}/trusted-certificates"}}`,
			want: testNamespace + "/" + DefaultTrustedCASecretName},
		{name: "a Secret of the same name, named in full", ingress: `{enabled: true, annotations: {` + annotation + `: ` + testNamespace + `/trusted-certificates}}`,
			want: testNamespace + "/trusted-certificates"},
		{name: "another Secret", ingress: `{enabled: true, annotations: {` + annotation + `: infra/client-ca}}`, want: "infra/client-ca"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Convert(decode(t, "global: {hostName: ilm.example.com, trusted: {certificates: PEM}}\ningress: "+tt.ingress), "ilm", testNamespace)
			assert.Equal(t, tt.want, r.Platform.Spec.Edge.Annotations[annotation])
		})
	}

	for _, path := range []string{"trusted", "core.trusted"} {
		t.Run("the CA under "+path, func(t *testing.T) {
			values := withPath(decode(t, `{ingress: {enabled: true}}`), strings.Split(path+".certificates", "."), "PEM")
			r := Convert(values, "ilm", testNamespace)
			assert.Equal(t, DefaultTrustedCASecretName, r.Platform.Spec.Common.TrustedCertificates.SecretRef)
			assert.Equal(t, testNamespace+"/"+DefaultTrustedCASecretName, r.Platform.Spec.Edge.Annotations[annotation])
			assert.Empty(t, r.unmapped)
		})
	}

	for secret, want := range map[string]bool{"old/trusted-certificates": true, "infra/client-ca": false} {
		t.Run("a report for "+secret, func(t *testing.T) {
			r := Convert(decode(t, `{ingress: {enabled: true, annotations: {`+annotation+`: `+secret+`}}}`), "ilm", testNamespace)
			assert.Equal(t, secret, r.Platform.Spec.Edge.Annotations[annotation])
			assert.Equal(t, want, strings.Contains(strings.Join(r.customization, "\n"), "goes away with the release"))
		})
	}

	t.Run("no CA in the values", func(t *testing.T) {
		r := Convert(decode(t, `{ingress: {enabled: true, annotations: {`+annotation+`: "{{ .Release.Namespace }}/trusted-certificates"}}}`), "ilm", testNamespace)
		assert.Contains(t, strings.Join(r.customization, "\n"), "the values have no trusted CA bundle")
	})

	for _, block := range []string{"global", "core"} {
		t.Run("an empty placeholder for --set-file under "+block, func(t *testing.T) {
			r := Convert(decode(t, `{`+block+`: {trusted: {certificates: ""}}, ingress: {enabled: true}}`), "ilm", testNamespace)
			assert.Equal(t, DefaultTrustedCASecretName, r.Platform.Spec.Common.TrustedCertificates.SecretRef)
			assert.Equal(t, testNamespace+"/"+DefaultTrustedCASecretName, r.Platform.Spec.Edge.Annotations[annotation])
		})
	}

	for admin, generated := range map[string]bool{
		"source: generated": true, "enabled: false, source: generated": true, "enabled: true, source: external": false,
	} {
		t.Run("the CA of the administrator, "+admin, func(t *testing.T) {
			r := Convert(decode(t, `{registerAdmin: {`+admin+`}, ingress: {enabled: true}}`), "ilm", testNamespace)
			assert.Equal(t, generated, strings.Contains(strings.Join(r.customization, "\n"), "registerAdmin.source: generated"))
			assert.Equal(t, generated, r.Platform.Spec.Common.TrustedCertificates.SecretRef == DefaultTrustedCASecretName)
			assert.Equal(t, generated, len(r.secretTODOs) > 0 && strings.Contains(r.secretTODOs[0].reason, "Secret trusted-certificates"))
			assert.Equal(t, generated, r.Platform.Spec.Edge.Annotations[annotation] == testNamespace+"/"+DefaultTrustedCASecretName)
		})
	}

	t.Run("another annotation with the same value", func(t *testing.T) {
		r := Convert(decode(t, `{global: {trusted: {certificates: PEM}}, ingress: {annotations: {a: "{{ .Release.Namespace }}/trusted-certificates"}}}`), "ilm", testNamespace)
		assert.Equal(t, testNamespace+"/trusted-certificates", r.Platform.Spec.Edge.Annotations["a"])
	})
}

// TestConvert_ReportsRemovedKeys pins that a key the chart no longer has is reported by the path the values set it at,
// and changes nothing else in the result.
func TestConvert_ReportsRemovedKeys(t *testing.T) {
	const rest = `
global: {hostName: ilm.example.com, httpProxy: "http://proxy:3128"}
image: {name: core, tag: "2.22.0"}
autoscaling: {enabled: true}
apiGateway: {trustedIps: 10.0.0.0/8, autoscaling: {enabled: true}}
`
	want := Convert(decode(t, rest), "ilm", testNamespace)

	tests := []struct {
		name   string
		path   string
		value  interface{}
		reason string
	}{
		{name: "a component that is gone", path: "utilsService", value: vals{"enabled": true, "replicaCount": 3.0}, reason: "no longer part of ILM"},
		{name: "a dependency tag", path: "tags.fe", value: false, reason: "enabled key"},
		{name: "a key that has another place", path: "httpProxy", value: "http://user:secret@proxy", reason: "global.httpProxy"},
		{name: "a key of a component", path: "apiGateway.autoscaling.minReplicas", value: 2.0, reason: "no template read it"},
		{name: "a key of Core", path: "core.autoscaling.minReplicas", value: 2.0, reason: "no template read it"},
		{name: "a key of Core in the old layout", path: "autoscaling.minReplicas", value: 2.0, reason: "no template read it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Convert(withPath(decode(t, rest), strings.Split(tt.path, "."), tt.value), "ilm", testNamespace)

			reported := strings.TrimSuffix(tt.path, ".fe")
			line := unmappedLine(t, got, reported)
			assert.Contains(t, line, "removed from the chart in ILM 2.22.0")
			assert.Contains(t, line, tt.reason)
			assert.NotContains(t, line, "secret")
			assert.ElementsMatch(t, append([]string{line}, want.unmapped...), got.unmapped)
			assert.Equal(t, want.customization, got.customization)
			assert.Equal(t, want.secretTODOs, got.secretTODOs)
			assert.Equal(t, want.Platform, got.Platform)
		})
	}

	t.Run("a removed key of Core in both layouts is no conflict", func(t *testing.T) {
		got := Convert(decode(t, `{autoscaling: {minReplicas: 1}, core: {autoscaling: {minReplicas: 2}}}`), "ilm", testNamespace)
		assert.Len(t, got.unmapped, 2)
		assert.Equal(t, Convert(vals{}, "ilm", testNamespace).customization, got.customization)
	})

	t.Run("an empty value is not reported", func(t *testing.T) {
		got := Convert(decode(t, `{tags: {}, httpProxy: "", utilsService: ~}`), "ilm", testNamespace)
		assert.Empty(t, got.unmapped)
	})
}
