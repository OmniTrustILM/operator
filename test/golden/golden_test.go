/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

// Package golden is the operator's cross-variant full-render regression net. For each
// use-case VARIANT it builds a Platform CR, renders the operator's OWN output via the
// builders (RenderPlatform), serializes the rendered objects to stable, canonical YAML,
// and asserts it is byte-for-byte equal to a checked-in golden file
// (test/golden/<variant>.golden.yaml). The golden files ARE the operator's spec: any
// render change that alters the shipped objects shows up here as a precise diff against
// the recorded output, across the full breadth of shipped use cases.
//
// The matrix is data-driven: a []variant table drives TestGoldenVariants, each entry
// pairing a variant name with the Platform CR that enables its feature set. The variant
// set covers the breadth the project ships: the minimal smoke, the three cert-managed /
// BYO edge modes (internal CA chain, ACME / letsEncrypt, bring-your-own TLS Secret), the
// Gateway API edge, the utils on/off toggle, the MCP server on a managed Keycloak and with an
// external identity provider, external messaging, the gateway cors / request-logging /
// management-UI options, and the managed CloudNativePG database with the default-on pooler and
// with the pooler opted out (direct-connection wiring).
//
// RenderPlatform does not return the managed Keycloak objects, which the controller applies
// through its own gate. TestGoldenManagedKeycloakResolved snapshots them for one variant in the
// same way (testdata/<variant>-resolved.golden.yaml).
//
// Regenerating the golden files: when an intentional render change updates the shipped
// objects, re-record every golden with
//
//	UPDATE_GOLDEN=1 go test ./test/golden/...
//
// then review the resulting diff (it is the operator's new spec) before committing.
package golden

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	platformbuilder "github.com/OmniTrustILM/operator/internal/builder/platform"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	// namespace is the namespace every variant renders into.
	namespace = "ilm"
	// instanceName is the Platform CR name (and resource-prefix) every variant uses, so
	// the recorded golden names are stable across runs.
	instanceName = "ilm"
	// operatorNamespace is the namespace the operator renders from; the platform's ingress
	// default-deny admits the operator's pods from it.
	operatorNamespace = "ilm-operator-system"
	// goldenDir is the directory holding the checked-in golden files.
	goldenDir = "testdata"
	// docSeparator joins serialized objects into a single multi-document YAML stream.
	docSeparator = "---\n"
	// version2190 pins a variant to the 2.19.0 bundle.
	version2190 = "2.19.0"
	// version2200 pins a variant to the 2.20.0 bundle.
	version2200 = "2.20.0"
	// version2210 pins a variant to the 2.21.0 bundle.
	version2210 = "2.21.0"
	// version2220 pins a variant to the 2.22.0 preview bundle.
	version2220 = "2.22.0"
	// hostName is the public host name of the variants that need one.
	hostName = "ilm.example.com"
)

// updateGolden, when true (UPDATE_GOLDEN=1 in the environment, or -update on the test
// binary), rewrites every golden file from the current render instead of comparing.
var updateGolden = flag.Bool("update", envTruthy("UPDATE_GOLDEN"),
	"rewrite the golden files from the current render (also honored via UPDATE_GOLDEN=1)")

// envTruthy reports whether the named env var is set to a truthy value (1/true/yes).
func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ---- shared CR building blocks ----------------------------------------------

// ptr returns a pointer to v, for setting optional pointer CR fields.
func ptr[T any](v T) *T { return &v }

// baseDatabaseSpec / baseMessagingSpec are the minimum DB + messaging wiring every
// variant needs (the platform always requires DB + messaging credentials). External DB
// + broker keep the render deterministic without a live cluster.
func baseDatabaseSpec() otilmv1alpha1.DatabaseSpec {
	return otilmv1alpha1.DatabaseSpec{
		Mode: "external", Host: "db.example.com", Port: 5432, Name: "ilm",
		Credentials: &otilmv1alpha1.CredentialsRef{SecretRef: "core-secret"},
	}
}

func baseMessagingSpec() otilmv1alpha1.MessagingSpec {
	return otilmv1alpha1.MessagingSpec{
		Mode: "external", BrokerType: "rabbitmq", Host: "messaging-service",
		Port: 5672, VirtualHost: "ilm", Credentials: &otilmv1alpha1.CredentialsRef{SecretRef: "messaging-secret"},
	}
}

// fullFeatureSpec returns a PlatformSpec with the platform's default-enabled features
// wired (trusted certificates, provisioning, registerAdmin). Variants extend this with
// edge / utils / gateway / messaging as needed. The secret references are never rendered
// into object data (the operator injects them by reference at apply time).
func fullFeatureSpec() otilmv1alpha1.PlatformSpec {
	replicas := int32(1)
	return otilmv1alpha1.PlatformSpec{
		Common: otilmv1alpha1.CommonSpec{
			TrustedCertificates: otilmv1alpha1.TrustedCertificatesSpec{SecretRef: "trusted-certificates"},
		},
		Database:  baseDatabaseSpec(),
		Messaging: baseMessagingSpec(),
		Core: otilmv1alpha1.CoreSpec{
			ComponentSpec: otilmv1alpha1.ComponentSpec{Replicas: &replicas},
		},
		Provisioning: &otilmv1alpha1.ProvisioningSpec{
			APIURL: "https://prov.example.com", APIKeySecretRef: "provisioning-secret",
		},
		RegisterAdmin: &otilmv1alpha1.RegisterAdminSpec{
			Enabled:     true,
			Certificate: &otilmv1alpha1.AdminCertificateSpec{Enabled: ptr(true), Source: "provided", SecretRef: ptr("admin-certificate-secret")},
		},
	}
}

// platformFor wraps a PlatformSpec into a named Platform CR in the golden namespace.
func platformFor(spec otilmv1alpha1.PlatformSpec) *otilmv1alpha1.Platform {
	return &otilmv1alpha1.Platform{
		TypeMeta:   metav1.TypeMeta{APIVersion: "otilm.com/v1alpha1", Kind: "Platform"},
		ObjectMeta: metav1.ObjectMeta{Name: instanceName, Namespace: namespace},
		Spec:       spec,
	}
}

// ---- the variant matrix -----------------------------------------------------

// variant is one row of the matrix: a use-case name and the Platform CR enabling its
// feature set. The render of that CR is snapshotted to <name>.golden.yaml.
type variant struct {
	name     string
	platform *otilmv1alpha1.Platform
}

// variants returns the snapshot matrix, covering the breadth of shipped use cases.
func variants() []variant {
	return []variant{
		minimalVariant(),
		edgeInternalVariant(),
		edgeLetsEncryptVariant(),
		edgeBYOSecretVariant(),
		edgeGatewayAPIVariant(),
		edgeGatewayAPIRedirectVariant(),
		uiOffVariant(),
		gatewayOffVariant(),
		utilsOnVariant(),
		mcpOnVariant(),
		mcpExternalVariant(),
		managedKeycloakVariant(),
		externalMessagingVariant(),
		serviceBusEntraIDVariant(),
		serviceBusEntraIDTimeQualityVariant(),
		gatewayOptionsVariant(),
		managedDBVariant(),
		managedDBNoPoolerVariant(),
		databaseSocketTimeoutVariant(),
		version2190Variant(),
		version2200Variant(),
		version2210Variant(),
		version2220Variant(),
		timeQualityVariant(),
		coreInstanceIDVariant(),
		coreStatefulSetVariant(),
		managedMessagingVariant(),
		managedMessaging2210Variant(),
		managedHAVariant(),
		poolerPlacementVariant(),
	}
}

// minimalVariant: external DB + messaging, no edge, utils off. The smoke baseline; it
// is ALSO the utils-OFF render (utils defaults off), so the utils on/off behavior is
// covered by the diff between this golden and utils-on's.
func minimalVariant() variant {
	return variant{name: "minimal", platform: platformFor(fullFeatureSpec())}
}

// edgeInternalVariant: Ingress edge, TLS source internal (the self-signed CA chain:
// selfsigned-issuer -> ca-certificate -> ca-issuer), utils on.
func edgeInternalVariant() variant {
	spec := fullFeatureSpec()
	spec.Utils = otilmv1alpha1.UtilsSpec{Enabled: true}
	spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "ingress", ClassName: ptr("nginx"), Host: hostName,
		TLS: &otilmv1alpha1.EdgeTLSSpec{Source: "internal"},
	}
	return variant{name: "edge-internal", platform: platformFor(spec)}
}

// edgeLetsEncryptVariant: Ingress edge, TLS source letsEncrypt (staging ACME issuer);
// no self-signed CA chain is rendered.
func edgeLetsEncryptVariant() variant {
	spec := fullFeatureSpec()
	spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "ingress", ClassName: ptr("nginx"), Host: hostName,
		TLS: &otilmv1alpha1.EdgeTLSSpec{
			Source: "letsEncrypt",
			LetsEncrypt: &otilmv1alpha1.LetsEncryptSpec{
				Email: "ops@example.com", Environment: "staging",
			},
		},
	}
	return variant{name: "edge-letsencrypt", platform: platformFor(spec)}
}

// edgeBYOSecretVariant: Ingress edge, TLS source secret (bring-your-own). No
// cert-manager objects are rendered; the Ingress references the caller's TLS Secret.
func edgeBYOSecretVariant() variant {
	spec := fullFeatureSpec()
	spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "ingress", ClassName: ptr("nginx"), Host: hostName,
		TLS: &otilmv1alpha1.EdgeTLSSpec{Source: "secret", SecretRef: ptr("ilm-ingress-tls")},
	}
	return variant{name: "edge-byo-secret", platform: platformFor(spec)}
}

// edgeGatewayAPIVariant: the Gateway API edge (an operator-owned Gateway + HTTPRoute),
// with a BYO TLS Secret so no cert-manager objects are rendered.
func edgeGatewayAPIVariant() variant {
	spec := fullFeatureSpec()
	spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "gatewayAPI", Host: hostName,
		TLS:        &otilmv1alpha1.EdgeTLSSpec{Source: "secret", SecretRef: ptr("ilm-ingress-tls")},
		GatewayAPI: &otilmv1alpha1.GatewayAPISpec{GatewayClassName: ptr("istio")},
	}
	return variant{name: "edge-gatewayapi", platform: platformFor(spec)}
}

// edgeGatewayAPIRedirectVariant: the Gateway API edge with the redirect on: a second HTTPRoute sends HTTP to
// HTTPS, and the first serves the HTTPS listener only.
func edgeGatewayAPIRedirectVariant() variant {
	p := edgeGatewayAPIVariant().platform
	p.Spec.Edge.GatewayAPI.HTTPSRedirect = true
	return variant{name: "edge-gatewayapi-redirect", platform: p}
}

// uiOffVariant: version-2220 without the front-end: no object of it and no gateway route to it.
func uiOffVariant() variant {
	p := version2220Variant().platform
	p.Spec.FeAdministrator.Enabled = ptr(false)
	return variant{name: "ui-off", platform: p}
}

// gatewayOffVariant: the platform without the API gateway, behind the user's own Gateway: the HTTPRoute
// routes to the components, and each routed component admits the edge.
func gatewayOffVariant() variant {
	p := mcpOnVariant().platform
	p.Spec.Version = version2220
	p.Spec.Gateway.Enabled = ptr(false)
	p.Spec.Messaging.Management.Expose = true
	p.Spec.Edge = &otilmv1alpha1.EdgeSpec{
		Enabled: true, Type: "gatewayAPI",
		GatewayAPI: &otilmv1alpha1.GatewayAPISpec{ParentRef: &otilmv1alpha1.GatewayParentRef{Name: "shared-gateway"}},
	}
	return variant{name: "gateway-off", platform: p}
}

// utilsOnVariant: utils enabled — the utils Deployment/Service/SA must be
// PRESENT (the utils-OFF render is the minimal variant), and the gateway's /utils route
// follows the same gate.
func utilsOnVariant() variant {
	spec := fullFeatureSpec()
	spec.Utils = otilmv1alpha1.UtilsSpec{Enabled: true}
	return variant{name: "utils-on", platform: platformFor(spec)}
}

// mcpOnVariant: the MCP server enabled on a managed Keycloak behind a public host — the setup the
// CRD's validation requires — so its Deployment/Service/ServiceAccount must be PRESENT, carrying
// the delegation-mode environment. It pins the 2.21.0 bundle, the first that carries the MCP server.
func mcpOnVariant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2210
	spec.Common.HostName = hostName
	spec.Keycloak = &otilmv1alpha1.KeycloakSpec{
		Mode: "managed", Managed: &otilmv1alpha1.ManagedKeycloakSpec{Instances: 1},
	}
	spec.MCP = otilmv1alpha1.MCPSpec{Enabled: true}
	return variant{name: "mcp-on", platform: platformFor(spec)}
}

// mcpExternalVariant: mcp-on's platform with MCP signing its users in through an identity provider the
// platform does not manage, while the managed Keycloak keeps serving ILM's own sign-in, and with the
// outbound proxy set. Its diff against mcp-on's golden is the whole rendered delta: MCP's identity
// variables and client secret reference, the proxy variables Core and MCP both get, and the MCP
// delegate that Core's internal provider no longer lists.
func mcpExternalVariant() variant {
	p := mcpOnVariant().platform
	p.Spec.Common.Proxy = otilmv1alpha1.OutboundProxySpec{
		HTTP: "http://proxy.example.com:3128", HTTPS: "http://proxy.example.com:3128", NoProxy: "localhost,core,*.svc",
	}
	p.Spec.MCP.Identity = &otilmv1alpha1.MCPIdentitySpec{
		Mode:            "external",
		Issuer:          "https://idp.example.com/realms/corp",
		JWKSetURI:       "http://kc.idp.svc:8080/realms/corp/protocol/openid-connect/certs",
		TokenURI:        "http://kc.idp.svc:8080/realms/corp/protocol/openid-connect/token",
		ClientID:        "corp-mcp",
		ClientSecretRef: "mcp-idp-client",
		ExchangeMode:    "delegation",
	}
	return variant{name: "mcp-external", platform: p}
}

// managedKeycloakVariant: a managed Keycloak behind a public host, MCP left off, on the released
// 2.20.0 bundle. The render of a managed Keycloak platform without MCP must stay byte-identical
// across operator upgrades, because any change rolls Keycloak or Core on platforms that never
// turned MCP on. Two goldens pin it: managed-keycloak holds what RenderPlatform returns (Core's
// register-internal-keycloak.sh and its postStart hook, the gateway's /kc route and every other
// object) and managed-keycloak-resolved holds the Keycloak CR and the realm import that
// ResolveManagedKeycloak returns, which the controller applies separately.
func managedKeycloakVariant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2200
	spec.Common.HostName = hostName
	spec.Keycloak = &otilmv1alpha1.KeycloakSpec{
		Mode: "managed", Managed: &otilmv1alpha1.ManagedKeycloakSpec{Instances: 1},
	}
	return variant{name: "managed-keycloak", platform: platformFor(spec)}
}

// externalMessagingVariant: an external broker referenced by host/port, with a global
// additionalEnv passthrough applied to every component. The messaging ConfigMap
// publishes only host/port (no broker server-config); the broker itself is delegated
// (no StatefulSet/Secret rendered).
func externalMessagingVariant() variant {
	spec := fullFeatureSpec()
	spec.Messaging.Host = "test.messaging.com"
	spec.Messaging.Port = 7896
	spec.AdditionalEnv = []otilmv1alpha1.EnvVar{{Name: "OTEL_SDK_DISABLED", Value: "false"}}
	return variant{name: "external-messaging", platform: platformFor(spec)}
}

// serviceBusEntraIDVariant: an external Azure Service Bus that Core and the scheduler reach with
// Entra ID, so there is no credentials Secret, and no port, which then defaults to 5671.
func serviceBusEntraIDVariant() variant {
	spec := fullFeatureSpec()
	spec.Messaging.BrokerType = "servicebus"
	spec.Messaging.Authentication = "entraId"
	spec.Messaging.Host = "ilm.servicebus.windows.net"
	spec.Messaging.Port = 0
	spec.Messaging.Credentials = nil
	return variant{name: "servicebus-entra-id", platform: platformFor(spec)}
}

// serviceBusEntraIDTimeQualityVariant: the Entra ID platform with the monitor sidecar, which then
// gets no username/password and authenticates with its own Entra ID settings: inline IDs and the
// client secret by a keyed Secret reference.
func serviceBusEntraIDTimeQualityVariant() variant {
	p := serviceBusEntraIDVariant().platform
	clientSecret := "BROKER_AZURE_CLIENT_SECRET"
	p.Spec.Core.TimeQualityMonitor = &otilmv1alpha1.TimeQualityMonitorSpec{
		Enabled: true,
		Env: []otilmv1alpha1.EnvVar{
			{Name: "BROKER_AZURE_CREDENTIAL_TYPE", Value: "client-secret"},
			{Name: "BROKER_AZURE_TENANT_ID", Value: "00000000-0000-0000-0000-000000000001"},
			{Name: "BROKER_AZURE_CLIENT_ID", Value: "00000000-0000-0000-0000-000000000002"},
		},
		SecretRefs: []otilmv1alpha1.SecretRef{{
			Name: "time-quality-monitor-entra-id", Type: otilmv1alpha1.RefTypeEnv,
			Keys: []otilmv1alpha1.RefKeyMapping{{SecretKey: "client-secret", EnvVar: &clientSecret}},
		}},
	}
	return variant{name: "servicebus-entra-id-time-quality", platform: p}
}

// gatewayOptionsVariant: the gateway cors + request-logging options plus the messaging
// management-UI expose toggle. With an external broker the operator gates the /mq
// management route to managed messaging only, so it is omitted here.
func gatewayOptionsVariant() variant {
	spec := fullFeatureSpec()
	spec.Gateway = otilmv1alpha1.GatewaySpec{
		Cors:    otilmv1alpha1.GatewayCorsSpec{Enabled: true, Origins: []string{"*"}, ExposedHeaders: []string{"X-Auth-Token"}},
		Logging: otilmv1alpha1.GatewayLoggingSpec{Request: true},
	}
	spec.Messaging.Management.Expose = true
	return variant{name: "gateway-options", platform: platformFor(spec)}
}

// managedDBSpec returns fullFeatureSpec with the database switched to MANAGED (a
// CloudNativePG Cluster the operator delegates), keeping messaging external so only the
// DB render differs from the external variants. Version/Storage are pinned explicitly so
// the rendered CNPG image and PVC are deterministic and never track a BOM default bump.
func managedDBSpec() otilmv1alpha1.PlatformSpec {
	spec := fullFeatureSpec()
	spec.Database = otilmv1alpha1.DatabaseSpec{
		Mode: "managed",
		Managed: &otilmv1alpha1.ManagedDatabaseSpec{
			Instances: 3,
			Version:   "18",
			Storage:   otilmv1alpha1.StorageSpec{Size: "10Gi"},
		},
	}
	return spec
}

// managedDBVariant: a managed CloudNativePG database with the DEFAULT-ON pooler. Locks the
// full managed render — the CNPG Cluster plus the PgBouncer Pooler — alongside the wiring
// that routes the platform through the <cluster>-pooler Service.
func managedDBVariant() variant {
	return variant{name: "managed-db", platform: platformFor(managedDBSpec())}
}

// managedDBNoPoolerVariant: a managed CloudNativePG database with the pooler opted OUT
// (pgBouncer.managed=false). Locks the no-pooler render and the direct-connection wiring
// difference (the platform connects to <cluster>-rw, and no Pooler object is rendered).
func managedDBNoPoolerVariant() variant {
	spec := managedDBSpec()
	spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{Managed: false}
	return variant{name: "managed-db-no-pooler", platform: platformFor(spec)}
}

// databaseSocketTimeoutVariant: the managed database with the pooler and
// spec.database.socketTimeoutSeconds set. Locks the timeout on Core's and the scheduler's JDBC_URL
// and the migration connection (Flyway on Core, Liquibase on the scheduler) with socketTimeout=0.
func databaseSocketTimeoutVariant() variant {
	spec := managedDBSpec()
	spec.Database.SocketTimeoutSeconds = ptr(int32(30))
	return variant{name: "database-socket-timeout", platform: platformFor(spec)}
}

// version2190Variant: a platform PINNED to the 2.19.0 bundle, with proxy support on so
// the provision-instance-queue init container renders too. It is the byte-for-byte record of
// what "spec.version: 2.19.0" ships: the 2.19.0 image tags (core / frontend-administrator
// 2.19.0, auth 1.7.0, scheduler 1.1.1), the 2.19.0 wiring (the LOGGING_LEVEL_COM_OTILM rename),
// and the renamed proxy exchange (czertainly-proxy → ilm-proxy) in the queue-registration
// request.
func version2190Variant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2190
	spec.Common.Proxy = otilmv1alpha1.OutboundProxySpec{Enabled: true}
	return variant{name: "version-2190", platform: platformFor(spec)}
}

// version2200Variant: version2190Variant's CR pinned to the 2.20.0 bundle instead. Its diff
// against version-2190's golden is the whole workload delta of 2.20.0: the core,
// frontend-administrator, scheduler and auth tags, the platform-version annotation, Core's
// larger startup budget, and the log format variable this variant sets.
// The bundle's messaging additions render only for a managed broker, which
// TestResolveManagedMessaging2200IsAdditive covers.
func version2200Variant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2200
	spec.Common.Proxy = otilmv1alpha1.OutboundProxySpec{Enabled: true}
	spec.Common.Logging.Format = "ecs"
	return variant{name: "version-2200", platform: platformFor(spec)}
}

// version2210Variant: version2200Variant's CR pinned to the 2.21.0 bundle instead. Its diff
// against version-2200's golden is the whole rendered delta of the 2.21.0 bundle for that CR.
func version2210Variant() variant {
	p := version2200Variant().platform
	p.Spec.Version = version2210
	return variant{name: "version-2210", platform: p}
}

// version2220Variant: version2210Variant's CR pinned to the 2.22.0 preview bundle instead, with utils
// turned on. 2.22.0 has no utils, so its golden holds no utils object.
func version2220Variant() variant {
	p := version2210Variant().platform
	p.Spec.Version = version2220
	p.Spec.Utils.Enabled = true
	return variant{name: "version-2220", platform: p}
}

// timeQualityVariant: the 2.19.0 platform with BOTH time-quality controls on — Core's
// integration env and the monitor sidecar (external broker, so the monitor's credentials come
// from an explicit Secret reference). It is the byte-for-byte record of the private sidecar
// image resolution, the pod-level pull-secret union, the monitor's broker wiring and its
// resource block.
//
// The RESOURCES are set here explicitly and on purpose: fullFeatureSpec supplies no resources
// at all (VERIFIED: test/golden/golden_test.go:121-140), so a variant that left them unset
// would record a golden with no resources block and prove nothing about the one sidecar field
// that is neither image nor credentials.
func timeQualityVariant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2190
	spec.Common.Image.PullSecrets = []string{"registry-credentials"}
	spec.Messaging.TimeQuality = otilmv1alpha1.TimeQualitySpec{Enabled: true}
	spec.Core.TimeQualityMonitor = &otilmv1alpha1.TimeQualityMonitorSpec{
		Enabled:     true,
		Image:       otilmv1alpha1.ImageSpec{PullSecrets: []string{"private-registry-credentials"}},
		Credentials: &otilmv1alpha1.CredentialsRef{SecretRef: "time-quality-monitor-credentials"},
		Resources: &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("150M"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("300M")},
		},
	}
	return variant{name: "time-quality", platform: platformFor(spec)}
}

// coreInstanceIDVariant: a 2.19.0 platform with an EXPLICIT spec.core.instanceId on a
// single-replica Core. It is the byte-for-byte record of the plain-value PLATFORM_INSTANCE_ID
// render — the shape the CEL guards exist to protect — and its diff against version-2190's
// golden isolates the plain-value PLATFORM_INSTANCE_ID render, since that golden also runs
// with proxy support enabled (so the diff additionally covers PROXY_ENABLED/ENABLE_PROXIES,
// the PROXY_INSTANCE_ID fieldRef, and the provision-instance-queue init container), which is
// what makes an accidental fieldRef (the derived shape) or a missing gate visible in review.
func coreInstanceIDVariant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2190
	spec.Core.InstanceID = ptr(int32(7))
	spec.Core.Replicas = ptr(int32(1))
	return variant{name: "core-instance-id", platform: platformFor(spec)}
}

// coreStatefulSetVariant: a 2.19.0 platform whose Core renders as a multi-replica StatefulSet
// with NO explicit instanceId — the shipped multi-replica shape. It is the byte-for-byte
// record of the two things that shape depends on and nothing else asserts together: the
// downward-API PLATFORM_INSTANCE_ID projected from apps.kubernetes.io/pod-index, and the
// verify-instance-id init container standing FIRST, ahead of wait-for-auth.
func coreStatefulSetVariant() variant {
	spec := fullFeatureSpec()
	spec.Version = version2190
	spec.Core.WorkloadType = otilmv1alpha1.WorkloadKindStatefulSet
	spec.Core.Replicas = ptr(int32(3))
	return variant{name: "core-statefulset", platform: platformFor(spec)}
}

// managedMessagingSpec is a 2.20.0 platform on a managed single-node broker with the management
// UI exposed and Core's time-quality integration on, so the RabbitmqCluster carries the
// operator-owned additionalConfig and the topology includes the time-quality queues.
func managedMessagingSpec() otilmv1alpha1.PlatformSpec {
	spec := fullFeatureSpec()
	spec.Version = version2200
	spec.Messaging = otilmv1alpha1.MessagingSpec{
		Mode: "managed", BrokerType: "rabbitmq", Port: 5672,
		Managed: &otilmv1alpha1.ManagedMessagingSpec{
			Replicas: 1,
			Storage:  otilmv1alpha1.StorageSpec{Size: "5Gi"},
		},
		Management:  otilmv1alpha1.MessagingManagementSpec{Expose: true},
		TimeQuality: otilmv1alpha1.TimeQualitySpec{Enabled: true},
	}
	return spec
}

// managedMessagingVariant: the managed broker and its full topology (vhost, users, permissions,
// exchanges, queues, bindings) as the 2.20.0 bundle renders them.
func managedMessagingVariant() variant {
	return variant{name: "managed-messaging", platform: platformFor(managedMessagingSpec())}
}

// managedMessaging2210Variant: managedMessagingVariant's CR on the 2.21.0 bundle. Its diff
// against managed-messaging's golden is the 2.21.0 bundle's managed-broker delta.
func managedMessaging2210Variant() variant {
	spec := managedMessagingSpec()
	spec.Version = version2210
	return variant{name: "managed-messaging-2210", platform: platformFor(spec)}
}

// managedHAVariant: a three-copy managed platform — the high-availability profile, three database
// instances behind three pooler instances, a three-node broker and two Keycloak instances (whose
// CR TestGoldenManagedKeycloakResolved snapshots).
func managedHAVariant() variant {
	spec := managedMessagingSpec()
	spec.Common.HostName = hostName
	spec.HighAvailability = &otilmv1alpha1.HighAvailabilitySpec{Enabled: true}
	spec.Database = managedDBSpec().Database
	spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{
		Managed: true, Instances: 3, Parameters: map[string]string{"server_login_retry": "1"},
	}
	spec.Messaging.Managed.Replicas = 3
	spec.Keycloak = &otilmv1alpha1.KeycloakSpec{
		Mode: "managed", Managed: &otilmv1alpha1.ManagedKeycloakSpec{Instances: 2},
	}
	return variant{name: "managed-ha", platform: platformFor(spec)}
}

// poolerPlacementVariant: the managed database with its pooler spread one per node — a required
// pod anti-affinity on the pooler's label and a rollout that never surges.
func poolerPlacementVariant() variant {
	spec := managedDBSpec()
	zero := intstr.FromInt32(0)
	spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{
		Managed: true, Instances: 3,
		Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   "kubernetes.io/hostname",
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"cnpg.io/poolerName": "ilm-db-pooler"}},
			}},
		}},
		Strategy: &otilmv1alpha1.DeploymentStrategySpec{
			Type: "RollingUpdate", RollingUpdate: &otilmv1alpha1.RollingUpdateSpec{MaxSurge: &zero},
		},
	}
	return variant{name: "managed-db-pooler-placement", platform: platformFor(spec)}
}

// ---- the snapshot test ------------------------------------------------------

// TestGoldenVariants renders each variant, serializes it to canonical YAML, and asserts
// byte-equality against its checked-in golden file. With -update (or UPDATE_GOLDEN=1) it
// rewrites the golden files instead.
func TestGoldenVariants(t *testing.T) {
	for _, v := range variants() {
		t.Run(v.name, func(t *testing.T) {
			got, err := renderToYAML(v.platform)
			if err != nil {
				t.Fatalf("render variant %q: %v", v.name, err)
			}
			assertGolden(t, v.name, got)
		})
	}
}

// TestGoldenManagedKeycloakResolved snapshots the objects ResolveManagedKeycloak returns for the
// managed-keycloak variant's Platform: the Keycloak CR and the realm import. RenderPlatform does
// not return them, because the controller applies them through its own gate, so TestGoldenVariants
// cannot pin them. They go through the same serialization as the render.
func TestGoldenManagedKeycloakResolved(t *testing.T) {
	for _, v := range []variant{managedKeycloakVariant(), managedHAVariant()} {
		t.Run(v.name, func(t *testing.T) {
			// The controller defaults the shared image registry on its copy of the Platform before
			// it resolves these objects, so the snapshot does too.
			platformbuilder.DefaultImageRegistry(v.platform)
			got, err := serializeObjects(platformbuilder.ResolveManagedKeycloak(v.platform))
			if err != nil {
				t.Fatalf("resolve the managed Keycloak objects of variant %q: %v", v.name, err)
			}
			assertGolden(t, v.name+"-resolved", got)
		})
	}
}

// assertGolden asserts that got is byte-equal to the golden file <name>.golden.yaml. With -update
// (or UPDATE_GOLDEN=1) it rewrites that file from got instead.
func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join(goldenDir, name+".golden.yaml")

	if *updateGolden {
		if err := os.MkdirAll(goldenDir, 0o755); err != nil { //nolint:gosec // test fixture dir
			t.Fatalf("create golden dir: %v", err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil { //nolint:gosec // golden fixture, world-readable by design
			t.Fatalf("write golden %q: %v", path, err)
		}
		t.Logf("updated golden file %s (%d bytes)", path, len(got))
		return
	}

	want, err := os.ReadFile(path) //nolint:gosec // path is a fixed in-repo fixture name
	if err != nil {
		t.Fatalf("read golden %q: %v (run `UPDATE_GOLDEN=1 go test ./test/golden/...` to create it)", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("render %q does not match golden file %s.\n"+
			"If this change is intentional, regenerate with `UPDATE_GOLDEN=1 go test ./test/golden/...` and review the diff.\n\n%s",
			name, path, firstDiff(want, got))
	}
}

// renderToYAML renders the operator's objects for a CR and serializes them with serializeObjects.
func renderToYAML(p *otilmv1alpha1.Platform) ([]byte, error) {
	return serializeObjects(platformbuilder.RenderPlatform(p, operatorNamespace))
}

// serializeObjects serializes objects to a stable, canonical multi-document YAML stream: each
// typed object is converted to unstructured with its GVK populated from the scheme, the
// objects are sorted by (apiVersion, kind, namespace, name), and each is marshaled via
// sigs.k8s.io/yaml (which sorts map keys), so the output is deterministic across runs.
func serializeObjects(rendered []client.Object) ([]byte, error) {
	scheme, err := operatorScheme()
	if err != nil {
		return nil, err
	}

	objs := make([]*unstructured.Unstructured, 0, len(rendered))
	for _, o := range rendered {
		u, err := toUnstructured(scheme, o)
		if err != nil {
			return nil, err
		}
		normalize(u)
		objs = append(objs, u)
	}

	sortObjects(objs)

	var buf bytes.Buffer
	for _, u := range objs {
		doc, err := yaml.Marshal(u.Object)
		if err != nil {
			return nil, fmt.Errorf("marshal %s/%s: %w", u.GetKind(), u.GetName(), err)
		}
		buf.WriteString(docSeparator)
		buf.Write(doc)
	}
	return buf.Bytes(), nil
}

// operatorScheme registers the types RenderPlatform can emit so typed objects convert to
// unstructured with their apiVersion/kind set (the managed-infra / edge objects are
// already unstructured with a preset GVK).
func operatorScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := otilmv1alpha1.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := monitoringv1.AddToScheme(s); err != nil {
		return nil, err
	}
	return s, nil
}

// toUnstructured converts a typed client.Object to *unstructured.Unstructured, ensuring
// the GVK is set (typed objects often leave TypeMeta empty); an already-unstructured
// object is returned as-is with its preset GVK.
func toUnstructured(scheme *runtime.Scheme, o client.Object) (*unstructured.Unstructured, error) {
	if u, ok := o.(*unstructured.Unstructured); ok {
		return u, nil
	}
	gvks, _, err := scheme.ObjectKinds(o)
	if err != nil {
		return nil, fmt.Errorf("object kinds for %T: %w", o, err)
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return nil, fmt.Errorf("to unstructured %T: %w", o, err)
	}
	u := &unstructured.Unstructured{Object: content}
	if len(gvks) > 0 {
		u.SetGroupVersionKind(gvks[0])
	}
	return u, nil
}

// normalize drops non-semantic noise the scheme converter injects so the golden records
// desired API state, not serializer artifacts: the empty status sub-object and the
// always-nil metadata.creationTimestamp that runtime conversion adds for typed objects.
func normalize(u *unstructured.Unstructured) {
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	// The converter also stamps a nil creationTimestamp inside the pod-template metadata
	// of workloads; drop it there too.
	unstructured.RemoveNestedField(u.Object, "spec", "template", "metadata", "creationTimestamp")
	// JobTemplate / volumeClaimTemplate-style nested templates are not used by the
	// platform render, so the two paths above cover every emitted workload.
}

// sortObjects orders the rendered objects deterministically by (apiVersion, kind,
// namespace, name) so the golden stream is stable regardless of render append order.
func sortObjects(objs []*unstructured.Unstructured) {
	sort.SliceStable(objs, func(i, j int) bool {
		return sortKey(objs[i]) < sortKey(objs[j])
	})
}

// sortKey is the stable ordering key for a rendered object.
func sortKey(u *unstructured.Unstructured) string {
	return strings.Join([]string{u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName()}, "\x00")
}

// firstDiff returns a short, line-oriented description of the first differing line
// between want and got, to make a snapshot mismatch actionable without dumping the whole
// stream.
func firstDiff(want, got []byte) string {
	wantLines := strings.Split(string(want), "\n")
	gotLines := strings.Split(string(got), "\n")
	n := len(wantLines)
	if len(gotLines) < n {
		n = len(gotLines)
	}
	for i := 0; i < n; i++ {
		if wantLines[i] != gotLines[i] {
			return fmt.Sprintf("first diff at line %d:\n  golden: %q\n  render: %q", i+1, wantLines[i], gotLines[i])
		}
	}
	if len(wantLines) != len(gotLines) {
		return fmt.Sprintf("streams differ in length: golden has %d lines, render has %d lines", len(wantLines), len(gotLines))
	}
	return "streams differ (no line-level diff found; check trailing bytes)"
}
