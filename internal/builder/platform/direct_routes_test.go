/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// testVersionWithoutGateway is the first platform version that runs without the API gateway, and
// testVersionWithGateway the last one that needs it.
const (
	testVersionWithoutGateway = "2.22.0"
	testVersionWithGateway    = "2.21.0"
)

// directRule is one rule of the HTTPRoute, decoded into the fields the operator sets.
type directRule struct {
	Matches []struct {
		Path   struct{ Type, Value string }
		Method string
	}
	Filters []struct {
		Type       string
		URLRewrite struct {
			Path struct{ Type, ReplacePrefixMatch, ReplaceFullPath string }
		}
		RequestHeaderModifier struct{ Remove []string }
	}
	BackendRefs []struct {
		Name string
		Port int
	}
}

// edgeAnswer is what an edge does with a request: the backend and the path it gets, or a status.
type edgeAnswer struct {
	Backend string `yaml:"backend"`
	Path    string `yaml:"path"`
	Status  int    `yaml:"status"`
}

// withoutGateway turns the API gateway off, on a version that allows it, behind a Gateway API edge.
func withoutGateway(p *otilmv1alpha1.Platform) {
	p.Spec.Version = testVersionWithoutGateway
	p.Spec.Gateway.Enabled = boolPtr(false)
	p.Spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "gatewayAPI", Host: testEdgeHost,
		GatewayAPI: &otilmv1alpha1.GatewayAPISpec{ParentRef: &otilmv1alpha1.GatewayParentRef{Name: testSharedGW}},
	}
}

// everythingWithoutGateway is a platform without the API gateway and with every routed part on.
func everythingWithoutGateway(mutate ...func(*otilmv1alpha1.Platform)) *otilmv1alpha1.Platform {
	return mcpPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Messaging = managedMQPlatform(nil).Spec.Messaging
		p.Spec.Messaging.Management.Expose = true
		withoutGateway(p)
		for _, m := range mutate {
			m(p)
		}
	})
}

// routeRules returns the rules of the platform's HTTPRoute.
func routeRules(t *testing.T, p *otilmv1alpha1.Platform) []directRule {
	t.Helper()
	route := findUnstructured(t, ResolveEdge(p), "HTTPRoute", p.Name+"-platform-core")
	var spec struct{ Rules []directRule }
	raw, err := json.Marshal(route.Object["spec"])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &spec))
	return spec.Rules
}

// underPrefix reports whether path is prefix or below it, by whole segments.
func underPrefix(path, prefix string) bool {
	prefix = strings.TrimSuffix(prefix, "/")
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// selectRule returns the rule Gateway API selects for a request and the prefix it matched: an exact
// path wins, then the longest prefix.
func selectRule(rules []directRule, method, path string) (rule *directRule, prefix string) {
	for i := range rules {
		for _, m := range rules[i].Matches {
			switch {
			case m.Method != "" && m.Method != method:
			case m.Path.Type == httpRoutePathExact && m.Path.Value == path:
				return &rules[i], path
			case m.Path.Type == httpRoutePathPrefix && underPrefix(path, m.Path.Value) && len(m.Path.Value) > len(prefix):
				rule, prefix = &rules[i], m.Path.Value
			}
		}
	}
	return rule, prefix
}

// answerOf returns what the rules do with a request such as "GET /login?x=1".
func answerOf(rules []directRule, request string) edgeAnswer {
	method, address, _ := strings.Cut(request, " ")
	path, query, hasQuery := strings.Cut(address, "?")
	rule, prefix := selectRule(rules, method, path)
	if rule == nil {
		return edgeAnswer{Status: 404}
	}
	for _, f := range rule.Filters {
		switch f.URLRewrite.Path.Type {
		case httpRouteReplaceFullPath:
			path = f.URLRewrite.Path.ReplaceFullPath
		case httpRouteReplacePrefixMatch:
			rest := strings.TrimPrefix(strings.TrimPrefix(path, strings.TrimSuffix(prefix, "/")), "/")
			path = f.URLRewrite.Path.ReplacePrefixMatch
			if rest != "" {
				path = strings.TrimSuffix(path, "/") + "/" + rest
			}
		}
	}
	if hasQuery {
		path += "?" + query
	}
	return edgeAnswer{Backend: rule.BackendRefs[0].Name, Path: path}
}

// The published request list says what every edge answers; the direct rules give the same answers.
func TestDirectRoutesAnswerTheEdgeRequests(t *testing.T) {
	raw, err := os.ReadFile("testdata/edge-requests.yaml")
	require.NoError(t, err)
	var requests []struct {
		Request    string      `yaml:"request"`
		Answer     edgeAnswer  `yaml:",inline"`
		GatewayAPI *edgeAnswer `yaml:"gatewayApi"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &requests))
	require.NotEmpty(t, requests)

	services := map[string]string{
		"core": "core", "ui": feAdministratorName, "keycloak": testKeycloakName + "-service",
		"rabbitmq": testMessagingName, "mcp": testMCPName,
	}
	rules := routeRules(t, everythingWithoutGateway())
	answered := map[*directRule]bool{}
	for _, r := range requests {
		t.Run(r.Request, func(t *testing.T) {
			want := r.Answer
			if r.GatewayAPI != nil {
				want = *r.GatewayAPI
			}
			want.Backend = services[want.Backend]
			assert.Equal(t, want, answerOf(rules, r.Request))
		})
		method, address, _ := strings.Cut(r.Request, " ")
		path, _, _ := strings.Cut(address, "?")
		rule, _ := selectRule(rules, method, path)
		answered[rule] = true
	}
	delete(answered, nil)
	assert.Len(t, answered, len(rules), "the list holds a request for every rule")
}

func TestDirectRoutesFollowThePartsThatAreOn(t *testing.T) {
	cases := []struct {
		name    string
		off     func(*otilmv1alpha1.Platform)
		request string
	}{
		{"the front-end", func(p *otilmv1alpha1.Platform) { p.Spec.FeAdministrator.Enabled = boolPtr(false) }, "GET /administrator/"},
		{"Keycloak", func(p *otilmv1alpha1.Platform) { p.Spec.Keycloak = nil }, "GET /kc/realms/ilm"},
		{"RabbitMQ management", func(p *otilmv1alpha1.Platform) { p.Spec.Messaging.Management.Expose = false }, "GET /mq/"},
		{"MCP", func(p *otilmv1alpha1.Platform) { p.Spec.MCP.Enabled = false }, "GET /mcp"},
	}
	all := routeRules(t, everythingWithoutGateway())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotEmpty(t, answerOf(all, tc.request).Backend)
			rules := routeRules(t, everythingWithoutGateway(tc.off))
			assert.Equal(t, edgeAnswer{Status: 404}, answerOf(rules, tc.request))
			assert.Equal(t, "core", answerOf(rules, "GET /api").Backend, "the other routes stay")
		})
	}
}

// Core reads the client certificate header, so only the MCP rule removes it.
func TestDirectRoutesRemoveTheClientCertHeaderForMCPOnly(t *testing.T) {
	p := everythingWithoutGateway(func(p *otilmv1alpha1.Platform) {
		p.Spec.Core.ClientCertHeader = testCustomClientCertHeader
	})
	for _, rule := range routeRules(t, p) {
		var removed []string
		for _, f := range rule.Filters {
			removed = append(removed, f.RequestHeaderModifier.Remove...)
		}
		if rule.BackendRefs[0].Name == testMCPName {
			assert.Equal(t, []string{testCustomClientCertHeader}, removed)
		} else {
			assert.Empty(t, removed, "rule to %s", rule.BackendRefs[0].Name)
		}
	}
}

func TestDirectRoutesUseTheConfiguredPathsAndPorts(t *testing.T) {
	p := everythingWithoutGateway(func(p *otilmv1alpha1.Platform) {
		p.Spec.FeAdministrator.URL = otilmv1alpha1.FeAdministratorURLSpec{Base: "/ui", Login: "/signin", Logout: "/signout"}
		p.Spec.Core.Service = &otilmv1alpha1.ServiceSpec{Port: 9090}
	})
	rules := routeRules(t, p)
	assert.Equal(t, edgeAnswer{Backend: feAdministratorName, Path: "/a.js"}, answerOf(rules, "GET /ui/a.js"))
	assert.Equal(t, edgeAnswer{Backend: "core", Path: "/api/signin"}, answerOf(rules, "GET /signin"))
	assert.Equal(t, edgeAnswer{Backend: "core", Path: "/api/signout"}, answerOf(rules, "GET /signout"))
	core, _ := selectRule(rules, "GET", "/api")
	assert.Equal(t, 9090, core.BackendRefs[0].Port)
}

// objectsOf returns the kind and name of every rendered object that belongs to a component.
func objectsOf(objs []client.Object, names ...string) []string {
	var found []string
	for _, o := range objs {
		for _, name := range names {
			if o.GetName() == name {
				found = append(found, name)
			}
		}
	}
	return found
}

// withMonitorsAndHA gives the platform a ServiceMonitor, a PodDisruptionBudget and an autoscaler for
// the UI and the gateway.
func withMonitorsAndHA(p *otilmv1alpha1.Platform) {
	p.Spec.HighAvailability = &otilmv1alpha1.HighAvailabilitySpec{Enabled: true}
	metrics := &otilmv1alpha1.MetricsSpec{Enabled: true, ServiceMonitor: &otilmv1alpha1.ServiceMonitorSpec{Enabled: true}}
	scaling := &otilmv1alpha1.AutoscalingSpec{MaxReplicas: 3}
	p.Spec.FeAdministrator.Metrics, p.Spec.FeAdministrator.Autoscaling = metrics, scaling
	p.Spec.Gateway.Metrics, p.Spec.Gateway.Autoscaling = metrics, scaling
}

func TestSwitchedOffComponentsRenderNoObject(t *testing.T) {
	ui := []string{feAdministratorName, feConfigMapName}
	gateway := []string{gatewayName, globalConfigMapName, npAllowEdgeName}

	p := basePlatform()
	p.Spec.Version = testVersionWithoutGateway
	withMonitorsAndHA(p)
	on := RenderPlatform(p, testOperatorNamespace)
	assert.Len(t, objectsOf(on, ui...), 7, "ConfigMap, ServiceAccount, workload, Service, PDB, HPA, ServiceMonitor")
	assert.Len(t, objectsOf(on, gateway...), 8, "the same for the gateway, and its network policy")

	p.Spec.FeAdministrator.Enabled = boolPtr(true)
	p.Spec.Gateway.Enabled = boolPtr(true)
	assert.Equal(t, on, RenderPlatform(p, testOperatorNamespace), "an unset switch is on")

	p.Spec.FeAdministrator.Enabled = boolPtr(false)
	uiOff := RenderPlatform(p, testOperatorNamespace)
	assert.Empty(t, objectsOf(uiOff, ui...))
	assert.Len(t, objectsOf(uiOff, gateway...), 8)
	_, routed := serviceByName(parseKong(t, BuildGlobalConfigMap(p)), feAdministratorName)
	assert.False(t, routed, "Kong has no route to a UI that is off")

	p.Spec.Gateway.Enabled = boolPtr(false)
	bothOff := RenderPlatform(p, testOperatorNamespace)
	assert.Empty(t, objectsOf(bothOff, append(ui, gateway...)...))
}

func TestGatewayRendered(t *testing.T) {
	platform := func(enabled *bool, version string, fenced ...string) *otilmv1alpha1.Platform {
		p := fencedPlatform(otilmv1alpha1.MigrationPhaseDraining, fenced...)
		p.Spec.Version = version
		p.Spec.Gateway.Enabled = enabled
		return p
	}
	off := boolPtr(false)
	assert.True(t, GatewayRendered(platform(nil, testVersionWithoutGateway)))
	assert.True(t, GatewayRendered(platform(boolPtr(true), testVersionWithoutGateway)))
	assert.False(t, GatewayRendered(platform(off, testVersionWithoutGateway)))
	assert.True(t, GatewayRendered(platform(off, testVersionWithGateway)), "this version cannot run without it")
	assert.True(t, GatewayRendered(platform(off, testVersionWithoutGateway, gatewayName)), "the fence holds it")
	assert.False(t, GatewayRendered(platform(off, testVersionWithoutGateway, schedulerName)))
}

func TestMigrationFenceTargetsWithoutGateway(t *testing.T) {
	names := func(from string) []string {
		p := deployProvisioningPlatform()
		withoutGateway(p)
		p.Status.Upgrade = &otilmv1alpha1.UpgradeStatus{FromVersion: from, ToVersion: testVersionWithoutGateway}
		var out []string
		for _, target := range MigrationFenceTargets(p) {
			out = append(out, target.Name)
		}
		return out
	}
	assert.Equal(t, []string{schedulerName, provisioningName}, names(testVersionWithoutGateway))
	assert.Equal(t, []string{gatewayName, schedulerName, provisioningName}, names(testVersionWithGateway),
		"the platform still runs the gateway of the version it moves from")
}

// Each routed component lets the edge's namespace in to its own port, and nothing else does.
func TestNetworkPoliciesWithoutGateway(t *testing.T) {
	policies := func(p *otilmv1alpha1.Platform) map[string]int32 {
		got := map[string]int32{}
		for _, o := range allowEdgePolicies(p) {
			np := npByName([]client.Object{o}, o.GetName())
			require.Len(t, np.Spec.Ingress, 1)
			require.Len(t, np.Spec.Ingress[0].From, 1)
			require.Len(t, np.Spec.Ingress[0].Ports, 1)
			assert.Equal(t, map[string]string{"kubernetes.io/metadata.name": "traefik"},
				np.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels)
			component := np.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"]
			assert.Equal(t, "ilm-allow-edge-to-"+component, np.Name)
			got[component] = np.Spec.Ingress[0].Ports[0].Port.IntVal
		}
		return got
	}
	p := everythingWithoutGateway(func(p *otilmv1alpha1.Platform) {
		p.Spec.NetworkPolicy = &otilmv1alpha1.NetworkPolicySpec{IngressNamespace: "traefik"}
	})
	assert.Equal(t, map[string]int32{"core": 8080, feAdministratorName: 8080, testMCPName: 8080}, policies(p))
	assert.Equal(t, 5, countNetworkPolicies(RenderPlatformBase(p, testOperatorNamespace)))

	p.Spec.FeAdministrator.Enabled = boolPtr(false)
	p.Spec.MCP.Enabled = false
	assert.Equal(t, map[string]int32{"core": 8080}, policies(p))
}

// A Service override defaults its port to 8080, which is not the port the edge reaches the gateway on.
func TestNetworkPolicyKeepsTheGatewayPort(t *testing.T) {
	p := basePlatform()
	p.Spec.Gateway.Service = &otilmv1alpha1.ServiceSpec{Port: 8080}
	np := npByName(allowEdgePolicies(p), npAllowEdgeName)
	require.NotNil(t, np)
	assert.Equal(t, gatewayConsumerPort, int(np.Spec.Ingress[0].Ports[0].Port.IntVal))
}

func TestPublicLogoutPath(t *testing.T) {
	for url, want := range map[string]string{
		"": "/logout", "/logout": "/logout", "/api/logout": "/logout", "/api": "/logout",
		"/signout": "/signout", "/apis/logout": "/apis/logout",
	} {
		p := basePlatform()
		p.Spec.FeAdministrator.URL.Logout = url
		login, _ := serviceByName(parseKong(t, BuildGlobalConfigMap(p)), "core-login-logout")
		assert.Equal(t, []string{"/login", want}, login.Routes[0].Paths, "logout URL %q", url)
	}
}

func TestPostLogoutURL(t *testing.T) {
	const own = "https://ui.example.com/signed-out"
	p := managedKCPlatform(nil)
	p.Spec.Common.HostName = testEdgeHost
	_, _, uris := ilmClientURIs(t, p)
	assert.Equal(t, "https://ilm.example.com/administrator/", uris)
	assert.Equal(t, uris, internalProviderBody(t, p)["postLogoutUrl"])

	p.Spec.FeAdministrator.PostLogoutURL = own
	_, _, uris = ilmClientURIs(t, p)
	assert.Equal(t, own, uris, "Keycloak allows the address")
	assert.Equal(t, own, internalProviderBody(t, p)["postLogoutUrl"], "Core registers it")
}
