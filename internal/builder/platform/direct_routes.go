/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"net/http"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// Gateway API route vocabulary the rules below use.
const (
	httpRoutePathExact          = "Exact"
	httpRouteReplacePrefixMatch = "ReplacePrefixMatch"
	httpRouteReplaceFullPath    = "ReplaceFullPath"
)

// routeBackend is the Service a rule forwards to.
type routeBackend struct {
	name string
	port int32
}

// directRouteRules returns the HTTPRoute rules of an edge without the API gateway: the paths Kong
// serves (renderKongYAML), each routed to its component. Gateway API compares whole path segments
// and prefers the longer match, so the order carries no meaning.
//
// Only the MCP rule removes the client certificate header: Core reads it, and a filter on Core's
// routes would also remove the one the edge has set.
func directRouteRules(p *otilmv1alpha1.Platform) []interface{} {
	core := routeBackend{gatewayCoreHost, ResolveCore(p).Port}
	prefix := func(path string) map[string]interface{} { return pathMatch(httpRoutePathPrefix, path) }
	toCore := func(match map[string]interface{}, path string) interface{} {
		return routeRule(core, []interface{}{rewritePath(httpRouteReplacePrefixMatch, path)}, match)
	}

	// A rule that replaces a prefix may hold one match only, so EST has a rule for each method.
	est := func(method string) map[string]interface{} {
		match := prefix(gatewayESTPath)
		match["method"] = method
		return match
	}
	metadataPath := gatewayMetadataPath + gatewayCoreAPIPath

	rules := []interface{}{
		routeRule(core, nil, prefix(gatewayCoreAPIPath)),
		toCore(prefix(publicLoginPath(p)), gatewayCoreAPIPath+publicLoginPath(p)),
		toCore(prefix(publicLogoutPath(p)), gatewayCoreAPIPath+publicLogoutPath(p)),
		toCore(prefix(metadataPath), gatewayCoreAPIPath+metadataPath),
		toCore(est(http.MethodGet), gatewayCoreESTPath),
		toCore(est(http.MethodPost), gatewayCoreESTPath),
	}
	if FeAdministratorEnabled(p) {
		rules = append(rules, routeRule(
			routeBackend{gatewayFeHost, ResolveFeAdministrator(p).Port},
			[]interface{}{rewritePath(httpRouteReplacePrefixMatch, "/")}, prefix(publicFeBasePath(p))))
	}
	if KeycloakManaged(p) {
		rules = append(rules, routeRule(
			routeBackend{ManagedKeycloakServiceName(p), ManagedKeycloakServicePort}, nil, prefix(KeycloakRelativePath)))
	}
	if messagingManagementExposed(p) {
		rabbitmq := routeBackend{gatewayMessagingMgmtHost(p), gatewayMessagingMgmtPort}
		rules = append(rules,
			routeRule(rabbitmq, nil, prefix(gatewayMqPath+"/")),
			// RabbitMQ answers / with a redirect to /mq/.
			routeRule(rabbitmq, []interface{}{rewritePath(httpRouteReplaceFullPath, "/")}, pathMatch(httpRoutePathExact, gatewayMqPath)))
	}
	if MCPEnabled(p) {
		removeClientCert := map[string]interface{}{
			"type":                  "RequestHeaderModifier",
			"requestHeaderModifier": map[string]interface{}{"remove": []interface{}{clientCertHeaderName(p)}},
		}
		rules = append(rules, routeRule(
			routeBackend{mcpServerComponent, ResolveMCP(p).Port}, []interface{}{removeClientCert},
			prefix(mcpPublicPath), prefix(gatewayMetadataPath+mcpPublicPath), pathMatch(httpRoutePathExact, gatewayMetadataPath)))
	}
	return rules
}

// routeRule returns the HTTPRoute rule that sends what any of matches selects to backend.
func routeRule(backend routeBackend, filters []interface{}, matches ...interface{}) map[string]interface{} {
	rule := map[string]interface{}{
		"matches":     matches,
		"backendRefs": []interface{}{map[string]interface{}{"name": backend.name, "port": int64(backend.port)}},
	}
	if len(filters) > 0 {
		rule["filters"] = filters
	}
	return rule
}

// pathMatch returns an HTTPRoute match on the path alone.
func pathMatch(matchType, path string) map[string]interface{} {
	return map[string]interface{}{"path": map[string]interface{}{"type": matchType, "value": path}}
}

// rewritePath returns the filter that replaces the matched prefix, or the whole path. Its value
// field is named like its type, with a lower-case first letter.
func rewritePath(rewriteType, path string) map[string]interface{} {
	field := "replacePrefixMatch"
	if rewriteType == httpRouteReplaceFullPath {
		field = "replaceFullPath"
	}
	return map[string]interface{}{
		"type":       "URLRewrite",
		"urlRewrite": map[string]interface{}{"path": map[string]interface{}{"type": rewriteType, field: path}},
	}
}
