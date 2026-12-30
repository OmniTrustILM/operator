/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package convert

import (
	"fmt"
	"maps"
	"reflect"
	"strings"
)

// keyMove is one values key that has another path in the new layout of the umbrella chart.
type keyMove struct {
	// from is the path in the old layout, and to the path in the new one.
	from, to string
}

// layoutMoves lists the keys that moved when Core got its own chart. It is a copy of the "moved" list of
// charts/ilm/moved-keys.yaml in the repository OmniTrustILM/helm-charts and must be kept equal to it. The last two rows
// are of its "paired" list: names that the new layout sets both at the top level and under core.
var layoutMoves = []keyMove{
	{"image", "core.image"},
	{"replicaCount", "core.replicaCount"},
	{"autoscaling", "core.autoscaling"},
	{"workloadType", "core.workloadType"},
	{"service", "core.service"},
	{"volumes", "core.volumes"},
	{"opa", "core.opa"},
	{"timeQualityMonitor", "core.timeQualityMonitor"},
	{"initContainers", "core.initContainers"},
	{"sidecarContainers", "core.sidecarContainers"},
	{"additionalVolumes", "core.additionalVolumes"},
	{"additionalVolumeMounts", "core.additionalVolumeMounts"},
	{"additionalPorts", "core.additionalPorts"},
	{"additionalEnv", "core.additionalEnv"},
	{"logging", "core.logging"},
	{"platformInstanceId", "core.platformInstanceId"},
	{"javaOpts", "core.javaOpts"},
	{"serviceAccount", "core.serviceAccount"},
	{"podLabels", "core.podLabels"},
	{"podAnnotations", "core.podAnnotations"},
	{"podSecurityContext", "core.podSecurityContext"},
	{"database", "core.database"},
	{"registerInternalKeycloak", "core.registerInternalKeycloak"},
	{"clustering", "core.clustering"},
	{"curl", "core.curl"},
	{"messaging", "core.messaging"},
	{"trusted", "core.trusted"},
	{"registerAdmin", "core.registerAdmin"},
	{"auth.header.certificate", "global.auth.header.certificate"},
	{"provisioningRabbitMq.enabled", "global.provisioning.rabbitMq.enabled"},
	{"nameOverride", "core.nameOverride"},
	{"fullnameOverride", "core.fullnameOverride"},
}

// layoutLeftovers lists the blocks of the new layout that the converter drops once the moved keys are out of them:
// what is left only repeats values of other blocks, which the converter reads or reports there.
var layoutLeftovers = []string{"core.platform", "global.provisioning.rabbitMq"}

// normalizeLayout returns values in the old layout, the one the converter reads, and a finding for each key that both
// layouts set to different values. The value of the new layout wins. Keys under core that it does not know stay there.
// The caller's values are not changed: every map on a changed path is copied.
func normalizeLayout(values vals) (vals, []string) {
	var findings []string
	for _, move := range layoutMoves {
		value, rest, found := takePath(values, strings.Split(move.to, "."))
		if !found {
			continue
		}
		from := strings.Split(move.from, ".")
		if previous, others, both := takePath(rest, from); both {
			var differing []string
			value, differing = mergeLayouts(previous, value, move)
			findings = append(findings, differing...)
			rest = others
		} else if scalar := scalarOnPath(rest, from); scalar != "" {
			findings = append(findings, fmt.Sprintf(
				"%s is set at the top level to a value that is not a block; %s replaces it", scalar, move.to))
		}
		values = withPath(rest, from, value)
	}
	for _, path := range layoutLeftovers {
		_, values, _ = takePath(values, strings.Split(path, "."))
	}
	return values, findings
}

// takePath returns the value at path and a copy of node without it and without the maps that its removal leaves empty.
// When the path is not set it returns node itself and false.
func takePath(node vals, path []string) (interface{}, vals, bool) {
	value, found := node[path[0]]
	var child vals
	if len(path) > 1 {
		value, child, found = takePath(mapOf(value), path[1:])
	}
	if !found {
		return nil, node, false
	}
	rest := maps.Clone(node)
	if len(child) > 0 {
		rest[path[0]] = child
	} else {
		delete(rest, path[0])
	}
	return value, rest, true
}

// scalarOnPath returns the path of the first value above the end of path that is set and is not a map, which withPath
// replaces by a map. It returns "" when there is none.
func scalarOnPath(node vals, path []string) string {
	for i, key := range path[:len(path)-1] {
		value, set := node[key]
		child, isMap := value.(vals)
		if set && !isMap && !isEmpty(value) {
			return strings.Join(path[:i+1], ".")
		}
		node = child
	}
	return ""
}

// withPath returns a copy of node with value set at path.
func withPath(node vals, path []string, value interface{}) vals {
	out := maps.Clone(node)
	if len(path) > 1 {
		value = withPath(mapOf(node[path[0]]), path[1:], value)
	}
	out[path[0]] = value
	return out
}

// mergeLayouts merges the values that the two layouts set for one key: maps key by key, and anything else by taking the
// value of the new layout, with a finding when the two differ. The finding names the paths only, never the values.
func mergeLayouts(oldValue, newValue interface{}, key keyMove) (interface{}, []string) {
	oldMap, oldIsMap := oldValue.(vals)
	newMap, newIsMap := newValue.(vals)
	if !oldIsMap || !newIsMap {
		if reflect.DeepEqual(oldValue, newValue) {
			return newValue, nil
		}
		return newValue, []string{fmt.Sprintf(
			"%s is set both at the top level and as %s with different values; %s is used", key.from, key.to, key.to)}
	}
	var findings []string
	merged := maps.Clone(oldMap)
	for name, value := range newMap {
		if previous, both := oldMap[name]; both {
			var differing []string
			value, differing = mergeLayouts(previous, value, keyMove{key.from + "." + name, key.to + "." + name})
			findings = append(findings, differing...)
		}
		merged[name] = value
	}
	return merged, findings
}
