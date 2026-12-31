/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"fmt"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"sigs.k8s.io/yaml"
)

// The keys of a block that place its pods on nodes.
const (
	nodeSelectorKey = "nodeSelector"
	tolerationsKey  = "tolerations"
	affinityKey     = "affinity"
)

var placementKeys = []string{nodeSelectorKey, tolerationsKey, affinityKey}

// demoKey is the block of the switch that adds the chart's demo identity.
const demoKey = "demo"

// placementByHand names, for each chart that the conversion gives no component block, where its placement goes.
var placementByHand = map[string]string{
	"messagingService":     "with a managed broker, set it by hand in spec.messaging.managed.overrides",
	"keycloakInternal":     "with a managed Keycloak, set it by hand in spec.keycloak.managed.overrides",
	"pgBouncer":            "with a managed database, set it by hand in spec.database.pgBouncer, which takes affinity only and needs managed: true",
	"provisioningRabbitMq": "with provisioning.mode deploy, set it by hand in spec.provisioning.deploy",
}

// mapPlacement maps nodeSelector, tolerations and affinity of each component onto its own fields. It reports the ones
// of the charts in placementByHand, and the top-level ones, which place the jobs of the umbrella chart.
func (r *Result) mapPlacement(values vals, spec *otilmv1alpha1.PlatformSpec) {
	components := append(platformComponents(), componentMap{"apiGateway",
		func(s *otilmv1alpha1.PlatformSpec) *otilmv1alpha1.ComponentSpec { return &s.Gateway.ComponentSpec }})
	for _, cm := range components {
		// Core has its image at the top level, but its placement under core in every layout.
		key := componentSpecPath(cm.valuesKey)
		block, comp := mapOf(values[key]), cm.get(spec)
		mapPlacementValue(r, block, key, nodeSelectorKey, &comp.NodeSelector)
		mapPlacementValue(r, block, key, tolerationsKey, &comp.Tolerations)
		mapPlacementValue(r, block, key, affinityKey, &comp.Affinity)
	}
	for key, where := range placementByHand {
		r.flagPlacement(mapOf(values[key]), key+".", "the converted Platform has no field for it; "+where)
	}
	r.flagPlacement(values, "", "it places the jobs of the chart, which the operator does not run")
}

// mapPlacementValue copies block[name] onto field, or reports it when the field cannot hold it as written.
func mapPlacementValue[T any](r *Result, block vals, key, name string, field *T) {
	if isEmpty(block[name]) {
		return
	}
	var value T
	data, err := yaml.Marshal(block[name])
	if err == nil {
		err = yaml.UnmarshalStrict(data, &value)
	}
	if err != nil {
		// The error can quote the value, so the report leaves it out.
		r.unmapped = append(r.unmapped, fmt.Sprintf("%s.%s (not converted: it is not a valid %s)", key, name, name))
		return
	}
	*field = value
}

// flagPlacement reports each placement key that block sets, with the reason it is not converted.
func (r *Result) flagPlacement(block vals, prefix, reason string) {
	for _, name := range placementKeys {
		if !isEmpty(block[name]) {
			r.unmapped = append(r.unmapped, prefix+name+" (not converted: "+reason+")")
		}
	}
}

// flagDemo reports the switch of the chart's demo identity, which is under core or, in the layout before 2.22.0, at the
// top level, and whatever else is set there. The certificates it stands for are never written into the output.
func (r *Result) flagDemo(values vals) {
	const note = " (not converted: the operator has no demo identity. Set spec.common.trustedCertificates and " +
		"spec.registerAdmin to certificates of your own)"
	for prefix, block := range map[string]vals{demoKey: values, "core." + demoKey: mapOf(values["core"])} {
		demo, isMap := block[demoKey].(vals)
		if !isMap && !isEmpty(block[demoKey]) {
			r.unmapped = append(r.unmapped, prefix+note)
		}
		for key, value := range demo {
			if !isEmpty(value) && (key != "enabled" || value != false) {
				r.unmapped = append(r.unmapped, prefix+"."+key+note)
			}
		}
	}
}
