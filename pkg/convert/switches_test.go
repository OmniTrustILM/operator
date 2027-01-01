/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inBothLayouts converts doc with Core's image at the top level and under core, and returns the result, which must
// be the same.
func inBothLayouts(t *testing.T, doc string) *Result {
	t.Helper()
	oldValues, newValues := decode(t, doc), decode(t, doc)
	for _, values := range []vals{oldValues, newValues} { // an external broker, which leaves no finding of its own
		global, _ := values["global"].(vals)
		if global == nil {
			global = vals{}
			values["global"] = global
		}
		global["messaging"] = vals{"host": "mq.example.com"}
	}
	oldValues["image"] = vals{"tag": "2.22.0"}
	newValues["core"] = vals{"image": vals{"tag": "2.22.0"}}
	got, want := Convert(newValues, "ilm", testNamespace), Convert(oldValues, "ilm", testNamespace)
	require.Equal(t, want, got)
	return got
}

func TestConvertMapsTheSwitches(t *testing.T) {
	r := inBothLayouts(t, `
global:
  feAdministrator: {enabled: false, postLogoutUrl: "https://ui.example.com/bye"}
  apiGateway: {enabled: false}
apiGateway: {trustedIps: 10.0.0.0/8}
`)
	spec := r.Platform.Spec
	assert.Equal(t, ptrTo(false), spec.FeAdministrator.Enabled)
	assert.Equal(t, "https://ui.example.com/bye", spec.FeAdministrator.PostLogoutURL)
	assert.Equal(t, ptrTo(false), spec.Gateway.Enabled)
	assert.Equal(t, []string{"10.0.0.0/8"}, spec.Gateway.TrustedIPs, "the other gateway settings stay")
	assert.Contains(t, customizationNotes(r), "2.22.0 or later")
	assert.Empty(t, r.unmapped)
}

func TestConvertLeavesUnsetSwitchesOut(t *testing.T) {
	r := inBothLayouts(t, `global: {hostName: ilm.example.com}`)
	assert.Nil(t, r.Platform.Spec.FeAdministrator.Enabled)
	assert.Nil(t, r.Platform.Spec.Gateway.Enabled)
	assert.Empty(t, r.unmapped)
}

func TestConvertReportsTheComponentEnabledKeys(t *testing.T) {
	r := inBothLayouts(t, `{apiGateway: {enabled: false}, feAdministrator: {enabled: false}}`)
	assert.Nil(t, r.Platform.Spec.FeAdministrator.Enabled)
	assert.Nil(t, r.Platform.Spec.Gateway.Enabled)
	assert.Contains(t, unmappedLine(t, r, "apiGateway.enabled"), "global.apiGateway.enabled")
	assert.Contains(t, unmappedLine(t, r, "feAdministrator.enabled"), "global.feAdministrator.enabled")
}

func TestConvertMapsGatewayAPI(t *testing.T) {
	shared := &otilmv1alpha1.GatewayParentRef{Name: "shared", Namespace: ptrTo("infra"), SectionName: ptrTo("https")}
	tests := []struct {
		name, values  string
		want          *otilmv1alpha1.EdgeSpec
		unmapped      []string
		customization string
	}{
		{
			name: "the platform's host name",
			values: `
global: {hostName: ilm.example.com}
ingress: {enabled: false, certificate: {source: external}}
gatewayApi: {enabled: true, parentRefs: [{name: shared, namespace: infra, sectionName: https}], hostnames: [ilm.example.com]}`,
			want: &otilmv1alpha1.EdgeSpec{Enabled: true, Type: "gatewayAPI", GatewayAPI: &otilmv1alpha1.GatewayAPISpec{ParentRef: shared}},
		},
		{
			name: "what one edge cannot hold",
			values: `
global: {hostName: ilm.example.com}
ingress: {enabled: true}
gatewayApi:
  enabled: true
  parentRefs: [{name: shared, namespace: infra, sectionName: https, port: 443}, {name: second}]
  hostnames: [a.example.com, b.example.com]
  timeouts: {request: 60s}
  annotations: {a: b}`,
			want: &otilmv1alpha1.EdgeSpec{Enabled: true, Type: "gatewayAPI", Host: "a.example.com",
				GatewayAPI: &otilmv1alpha1.GatewayAPISpec{ParentRef: shared}},
			unmapped:      []string{"gatewayApi.annotations", "gatewayApi.hostnames", "gatewayApi.parentRefs", "gatewayApi.parentRefs[0].port", "gatewayApi.timeouts"},
			customization: "gatewayApi is used and the ingress block is not copied",
		},
		{
			name:          "no Gateway",
			values:        `{global: {hostName: ilm.example.com}, gatewayApi: {enabled: true}}`,
			want:          &otilmv1alpha1.EdgeSpec{Enabled: true, Type: "gatewayAPI", GatewayAPI: &otilmv1alpha1.GatewayAPISpec{}},
			customization: "gatewayApi.parentRefs is empty",
		},
		{
			name:   "no host name",
			values: `gatewayApi: {enabled: true, parentRefs: [{name: shared, namespace: infra, sectionName: https}]}`,
			want: &otilmv1alpha1.EdgeSpec{Enabled: true, Type: "gatewayAPI",
				GatewayAPI: &otilmv1alpha1.GatewayAPISpec{ParentRef: shared}},
			customization: noHostNameNote,
		},
		{
			name:   "off",
			values: `{global: {hostName: ilm.example.com}, gatewayApi: {enabled: false, parentRefs: [{name: shared}]}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := inBothLayouts(t, tt.values)
			assert.Equal(t, tt.want, r.Platform.Spec.Edge)
			require.Len(t, r.unmapped, len(tt.unmapped))
			for _, path := range tt.unmapped {
				unmappedLine(t, r, path)
			}
			if tt.customization == "" {
				assert.Empty(t, r.customization)
			} else {
				assert.Equal(t, 1, len(r.customization))
				assert.Contains(t, customizationNotes(r), tt.customization)
			}
		})
	}
}
