/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
