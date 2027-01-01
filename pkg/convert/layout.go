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
// charts/ilm/moved-keys.yaml in the repository OmniTrustILM/helm-charts and must be kept equal to it, which a test
// proves with a copy of that file. The last two rows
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

// removedKey is one values key that the umbrella chart no longer has.
type removedKey struct {
	// path is the key in the layout from 2.22.0, and reason says why it is gone.
	path, reason string
}

// unreadAutoscaling is the reason for the parts of the autoscaling blocks that the chart no longer has.
const unreadAutoscaling = "no template read it; autoscaling.enabled only leaves the replicas to an autoscaler of your own"

// formerIngressClass and formerIngressAnnotations are the defaults of the chart's ingress block up to 2.21.0, which
// applied while ingress.enabled was true. They are a copy of the "former_defaults" list of the same file as layoutMoves.
const formerIngressClass = "nginx"

var formerIngressAnnotations = map[string]string{
	"nginx.ingress.kubernetes.io/backend-protocol":       "HTTP",
	"nginx.ingress.kubernetes.io/auth-tls-verify-client": "optional",
	clientCAAnnotation: chartTrustedCA,
	"nginx.ingress.kubernetes.io/auth-tls-verify-depth":                 "3",
	"nginx.ingress.kubernetes.io/auth-tls-pass-certificate-to-upstream": "true",
	"nginx.ingress.kubernetes.io/proxy-buffer-size":                     "256k",
}

// clientCAAnnotation names the Secret with the CA of the client certificates, and oldIngressClassAnnotation the class
// of an Ingress from before spec.ingressClassName.
const (
	clientCAAnnotation        = "nginx.ingress.kubernetes.io/auth-tls-secret"
	oldIngressClassAnnotation = "kubernetes.io/ingress.class"
)

// releaseNamespace is the template for the namespace of the chart's release.
const releaseNamespace = "{{ .Release.Namespace }}"

// chartTrustedCASecret is the Secret that the chart creates with the trusted certificates, and chartTrustedCA is how
// the chart names it in an annotation.
const (
	chartTrustedCASecret = "trusted-certificates"
	chartTrustedCA       = releaseNamespace + "/" + chartTrustedCASecret
)

// removedKeys lists the keys that the chart no longer has. It is a copy of the "removed" list of the same file as
// layoutMoves.
var removedKeys = []removedKey{
	{"httpProxy", "no template read it; the proxy is set with global.httpProxy"},
	{"httpsProxy", "no template read it; the proxy is set with global.httpsProxy"},
	{"noProxy", "no template read it; the proxy is set with global.noProxy"},
	{"utilsService", "Utils Service is no longer part of ILM"},
	{"ilm-lib", "the library chart is chart-lib now"},
	{"core.autoscaling.minReplicas", unreadAutoscaling},
	{"core.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"apiGateway.autoscaling.minReplicas", unreadAutoscaling},
	{"apiGateway.autoscaling.maxReplicas", unreadAutoscaling},
	{"apiGateway.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"feAdministrator.autoscaling.minReplicas", unreadAutoscaling},
	{"feAdministrator.autoscaling.maxReplicas", unreadAutoscaling},
	{"feAdministrator.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"authService.autoscaling.minReplicas", unreadAutoscaling},
	{"authService.autoscaling.maxReplicas", unreadAutoscaling},
	{"authService.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"authOpaPolicies.autoscaling.minReplicas", unreadAutoscaling},
	{"authOpaPolicies.autoscaling.maxReplicas", unreadAutoscaling},
	{"authOpaPolicies.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"schedulerService.autoscaling.minReplicas", unreadAutoscaling},
	{"schedulerService.autoscaling.maxReplicas", unreadAutoscaling},
	{"schedulerService.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"messagingService.autoscaling.minReplicas", unreadAutoscaling},
	{"messagingService.autoscaling.maxReplicas", unreadAutoscaling},
	{"messagingService.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"provisioningRabbitMq.autoscaling.minReplicas", unreadAutoscaling},
	{"provisioningRabbitMq.autoscaling.maxReplicas", unreadAutoscaling},
	{"provisioningRabbitMq.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"pgBouncer.autoscaling.minReplicas", unreadAutoscaling},
	{"pgBouncer.autoscaling.maxReplicas", unreadAutoscaling},
	{"pgBouncer.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"keycloakInternal.autoscaling.minReplicas", unreadAutoscaling},
	{"keycloakInternal.autoscaling.maxReplicas", unreadAutoscaling},
	{"keycloakInternal.autoscaling.targetCPUUtilizationPercentage", unreadAutoscaling},
	{"apiGateway.config.default", "no template read it"},
	{"feAdministrator.url.base", "no template read it; the path of the UI is apiGateway.backend.fe.service.baseUrl"},
	{"tags", "a dependency is switched with its own enabled key"},
}

// layoutLeftovers lists the blocks of the new layout that the converter drops once the moved keys are out of them:
// what is left only repeats values of other blocks, which the converter reads or reports there.
var layoutLeftovers = []string{"core.platform", "global.provisioning.rabbitMq"}

// dropRemovedKeys returns values without the keys that the chart no longer has, and a finding for each that is set,
// under the path the values have it at. A key of Core is found in both layouts. It runs before normalizeLayout, so that
// a removed key set in both is no conflict.
func dropRemovedKeys(values vals) (vals, []string) {
	var findings []string
	for _, key := range removedKeys {
		for _, path := range layoutPaths(key.path) {
			value, rest, found := takePath(values, strings.Split(path, "."))
			if !found {
				continue
			}
			values = rest
			if !isEmpty(value) {
				findings = append(findings, fmt.Sprintf("%s (removed from the chart in ILM 2.22.0: %s)", path, key.reason))
			}
		}
	}
	return values, findings
}

// layoutPaths returns path, which is of the new layout, and its form in the old one when a move covers it.
func layoutPaths(path string) []string {
	for _, move := range layoutMoves {
		if rest, under := strings.CutPrefix(path, move.to+"."); under {
			return []string{path, move.from + "." + rest}
		}
	}
	return []string{path}
}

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
