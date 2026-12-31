/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ConnectorPhase represents the current phase of the Connector.
type ConnectorPhase string

// Connector lifecycle phase constants.
const (
	ConnectorPhasePending   ConnectorPhase = "Pending"
	ConnectorPhaseDeploying ConnectorPhase = "Deploying"
	ConnectorPhaseRunning   ConnectorPhase = "Running"
	ConnectorPhaseFailed    ConnectorPhase = "Failed"
	ConnectorPhaseUpdating  ConnectorPhase = "Updating"
	// ConnectorPhaseScaledDown is the settled state of a connector with spec.replicas: 0.
	ConnectorPhaseScaledDown ConnectorPhase = "ScaledDown"
)

// AuthType defines the authentication type for connector registration.
// +kubebuilder:validation:Enum=none;basic;certificate;apiKey;jwt
type AuthType string

// Authentication type constants for connector registration.
const (
	AuthTypeNone        AuthType = "none"
	AuthTypeBasic       AuthType = "basic"
	AuthTypeCertificate AuthType = "certificate"
	AuthTypeAPIKey      AuthType = "apiKey"
	AuthTypeJWT         AuthType = "jwt"
)

// LifecycleSpec defines lifecycle management settings for the connector.
type LifecycleSpec struct {
	// TerminationGracePeriodSeconds is the duration in seconds the pod needs to terminate gracefully.
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// PodDisruptionBudget defines the PDB configuration.
	// +optional
	PodDisruptionBudget *PDBSpec `json:"podDisruptionBudget,omitempty"`
}

// RegistrationAttribute defines a name/value pair for registration attributes.
type RegistrationAttribute struct {
	// Name is the attribute name.
	Name string `json:"name"`

	// Content is the arbitrary JSON value of the attribute. A list gives the attribute one value per
	// element.
	Content apiextensionsv1.JSON `json:"content"`

	// ContentType is the content type a custom attribute is defined with in the platform. Unset, it
	// follows from the JSON value: string, integer, float, boolean or object. Authentication
	// attributes do not use it.
	// +optional
	ContentType AttributeContentType `json:"contentType,omitempty"`
}

// AttributeContentType is a content type of a custom attribute.
// +kubebuilder:validation:Enum=string;text;integer;float;boolean;date;time;datetime;object;codeblock;file
type AttributeContentType string

// Content types that follow from a JSON value.
const (
	AttributeContentTypeString  AttributeContentType = "string"
	AttributeContentTypeInteger AttributeContentType = "integer"
	AttributeContentTypeFloat   AttributeContentType = "float"
	AttributeContentTypeBoolean AttributeContentType = "boolean"
	AttributeContentTypeObject  AttributeContentType = "object"
)

// ConnectorVersion is a version of the connector interface the platform registers.
// +kubebuilder:validation:Enum=v1;v2
type ConnectorVersion string

// Connector interface versions.
const (
	ConnectorVersionV1 ConnectorVersion = "v1"
	ConnectorVersionV2 ConnectorVersion = "v2"
)

// LabelValue is the value of a Kubernetes label.
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
type LabelValue string

// RegistrationVersion is one connector interface version to register.
type RegistrationVersion struct {
	// Version is the connector interface version.
	// +kubebuilder:validation:Required
	Version ConnectorVersion `json:"version"`

	// Name is the name this version registers under. Unset, registration.name. The platform
	// refuses two connectors with the same name, so two versions need two names.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Name string `json:"name,omitempty"`
}

// RegistrationSpec defines the platform registration configuration for the connector.
// +kubebuilder:validation:XValidation:rule="!has(self.versions) || size(self.versions) < 2 || (has(self.versions[0].name) ? self.versions[0].name : self.name) != (has(self.versions[1].name) ? self.versions[1].name : self.name)",message="two versions need two different names: set registration.versions[].name (unset, it is registration.name)"
type RegistrationSpec struct {
	// PlatformURL is the platform's BASE API URL — INCLUDING its /api prefix — that the
	// operator posts the connector registration to, e.g. https://ilm.example.com/api.
	//
	// Core serves its REST API under /api and the operator appends ONLY the versioned endpoint
	// (/v2/connector/register), so a platformUrl without the /api prefix produces a 404. A
	// platform served under an additional path prefix carries that here too, e.g.
	// https://gateway.example.com/ilm/api. A trailing slash is tolerated.
	// +kubebuilder:validation:Required
	PlatformURL string `json:"platformUrl"`

	// Name is the registration name of the connector.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// AuthType defines the authentication type for registration.
	// +kubebuilder:validation:Required
	AuthType AuthType `json:"authType"`

	// AuthAttributes defines authentication-related attributes.
	// +optional
	AuthAttributes []RegistrationAttribute `json:"authAttributes,omitempty"`

	// CustomAttributes defines custom registration attributes.
	// +optional
	CustomAttributes []RegistrationAttribute `json:"customAttributes,omitempty"`

	// Versions lists the connector interface versions to register. Unset, v2 is registered under
	// name. A version that has a uuid in status is never registered again.
	// +listType=map
	// +listMapKey=version
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +optional
	Versions []RegistrationVersion `json:"versions,omitempty"`

	// RemoveOnDelete removes the versions that have a uuid in status from the platform they were
	// registered with when the Connector is deleted. The platform must accept tokens of the
	// operator's ServiceAccount with platformUrl as their audience. A version the platform refuses to remove, for example because
	// it is in use, stays there, and the deletion continues.
	// +optional
	RemoveOnDelete bool `json:"removeOnDelete,omitempty"`
}

// HealthCheckSpec configures the Healthy condition, which covers the connector's dependencies
// beyond readiness.
// +kubebuilder:validation:XValidation:rule="!has(self.timeoutSeconds) || !has(self.periodSeconds) || self.timeoutSeconds <= self.periodSeconds",message="healthCheck.timeoutSeconds must be at most healthCheck.periodSeconds"
type HealthCheckSpec struct {
	// Setting enabled to false stops the check and removes the Healthy condition.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Path names the health endpoint on the connector's Service. The default asks /v2/health
	// and falls back to /v1/health.
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule="self.matches('^/([^%?#[:cntrl:]]|%[[:xdigit:]]{2})*$')",message="healthCheck.path must be a URL path: a leading /, printable characters other than ? and #, and % only in two-hex-digit escapes"
	// +optional
	Path string `json:"path,omitempty"`

	// PeriodSeconds sets the wait before a Running connector's next check. Any other reconcile
	// checks it too.
	// +kubebuilder:default=30
	// +kubebuilder:validation:Minimum=10
	// +optional
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`

	// TimeoutSeconds bounds one check, fallback included. A long wait holds one of the reconcile
	// workers that every Connector shares.
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`
}

// RegistrationStatusValue represents the registration state with the platform.
type RegistrationStatusValue string

// Registration status constants.
const (
	RegistrationStatusWaitingForApproval RegistrationStatusValue = "waitingForApproval"
	RegistrationStatusConnected          RegistrationStatusValue = "connected"
	RegistrationStatusFailed             RegistrationStatusValue = "failed"
	RegistrationStatusOffline            RegistrationStatusValue = "offline"
)

// RegistrationVersionStatus is the result of registering one connector interface version.
type RegistrationVersionStatus struct {
	// Version is the connector interface version.
	Version ConnectorVersion `json:"version"`

	// Name is the name the version was registered, or last tried, under.
	// +optional
	Name string `json:"name,omitempty"`

	// UUID is the unique identifier assigned by the platform.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// PlatformURL is the platform that issued the uuid: the platformUrl the version was registered
	// with, or the address it redirected to.
	// +optional
	PlatformURL string `json:"platformUrl,omitempty"`

	// Status is the registration status. Unset while a failed attempt is still to be retried.
	// +optional
	Status RegistrationStatusValue `json:"status,omitempty"`

	// RegisteredAt is the timestamp when the version was registered.
	// +optional
	RegisteredAt *metav1.Time `json:"registeredAt,omitempty"`

	// Message says why the last attempt failed.
	// +optional
	Message string `json:"message,omitempty"`

	// ObservedGeneration is the generation the result belongs to.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// FailedAttempts counts the attempts of this generation that failed and are to be retried.
	// +optional
	FailedAttempts int32 `json:"failedAttempts,omitempty"`

	// NextAttemptAt is the earliest time of the next attempt.
	// +optional
	NextAttemptAt *metav1.Time `json:"nextAttemptAt,omitempty"`
}

// RegistrationStatus defines the observed registration state. UUID, Status and RegisteredAt show
// the first version in the spec's order.
type RegistrationStatus struct {
	// UUID is the unique identifier assigned by the platform.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// Status is the current registration status.
	// +optional
	Status RegistrationStatusValue `json:"status,omitempty"`

	// RegisteredAt is the timestamp when the connector was registered.
	// +optional
	RegisteredAt *metav1.Time `json:"registeredAt,omitempty"`

	// Versions holds the result of each version. A registered version stays listed after it is
	// removed from the spec: the operator does not remove it from the platform then.
	// +listType=map
	// +listMapKey=version
	// +optional
	Versions []RegistrationVersionStatus `json:"versions,omitempty"`
}

// ConnectorPort is a further TCP port the connector listens on.
type ConnectorPort struct {
	// Name is the name of the port on the container and on the Service.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^([0-9]+-)*[0-9]*[a-z][a-z0-9]*(-[a-z0-9]+)*$`
	// +kubebuilder:validation:XValidation:rule="self != 'http'",message="http is the name of the port in service.port"
	Name string `json:"name"`

	// Port is the number of the port, the same on the container and on the Service.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// IngressFrom lists further sources admitted to this port only, in addition to the sources
	// admitted to every port. Each item names either an ipBlock alone, or a namespaceSelector
	// and/or a podSelector.
	// +kubebuilder:validation:items:XValidation:rule="has(self.ipBlock) ? !has(self.namespaceSelector) && !has(self.podSelector) : has(self.namespaceSelector) || has(self.podSelector)",message="an ingressFrom item needs either an ipBlock alone, or a namespaceSelector and/or podSelector"
	// +optional
	IngressFrom []networkingv1.NetworkPolicyPeer `json:"ingressFrom,omitempty"`
}

// ConnectorEnvVar defines an environment variable of a connector.
// +kubebuilder:validation:XValidation:rule="!has(self.valueFrom) || !has(self.value) || size(self.value) == 0",message="an env entry takes either value or valueFrom"
type ConnectorEnvVar struct {
	// Name is the environment variable name.
	Name string `json:"name"`

	// Value is the environment variable value. Neither value nor valueFrom sets an empty string.
	// +optional
	Value string `json:"value,omitempty"`

	// ValueFrom takes the value from the pod or from the resources of the connector's container.
	// For a key of a Secret or a ConfigMap use secretRefs or configMapRefs.
	// +optional
	ValueFrom *ConnectorEnvVarSource `json:"valueFrom,omitempty"`
}

// ConnectorEnvVarSource is the source of an environment variable's value.
// +kubebuilder:validation:XValidation:rule="has(self.fieldRef) != has(self.resourceFieldRef)",message="valueFrom needs exactly one of fieldRef and resourceFieldRef; for a key of a Secret or a ConfigMap use secretRefs or configMapRefs"
type ConnectorEnvVarSource struct {
	// FieldRef selects a field of the pod.
	// +optional
	FieldRef *ConnectorFieldRef `json:"fieldRef,omitempty"`

	// ResourceFieldRef selects a resource limit or request of the connector's container.
	// +optional
	ResourceFieldRef *ConnectorResourceFieldRef `json:"resourceFieldRef,omitempty"`
}

// ConnectorFieldRef selects a field of the connector's pod.
type ConnectorFieldRef struct {
	// FieldPath is the path of the field: metadata.name, metadata.namespace, metadata.uid,
	// metadata.labels['<key>'], metadata.annotations['<key>'], spec.nodeName,
	// spec.serviceAccountName, status.hostIP, status.hostIPs, status.podIP or status.podIPs.
	// The length limit keeps the prefix of a key within the 253 characters Kubernetes allows.
	// +kubebuilder:validation:MaxLength=274
	// +kubebuilder:validation:Pattern=`^(metadata\.(name|namespace|uid)|metadata\.(labels\['([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?|annotations\['([A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?(\.[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?)*/)?)([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]'\]|spec\.(nodeName|serviceAccountName)|status\.(hostIP|hostIPs|podIP|podIPs))$`
	FieldPath string `json:"fieldPath"`
}

// ConnectorResourceFieldRef selects a resource limit or request of the connector's container.
// +kubebuilder:validation:XValidation:rule="!has(self.divisor) || (self.resource.endsWith('.cpu') ? self.divisor in ['0', '1', '1m'] : self.divisor != '1m')",message="divisor must be 1 or 1m for cpu, and 1 or one unit from 1k to 1E or from 1Ki to 1Ei for the other resources"
type ConnectorResourceFieldRef struct {
	// Resource is the limit or request: limits or requests, a dot, and cpu, memory,
	// ephemeral-storage or hugepages-<size>.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^(limits|requests)\.(cpu|memory|ephemeral-storage|hugepages-[0-9]+[A-Za-z]*)$`
	Resource string `json:"resource"`

	// Divisor is the unit of the value. Unset or 0, it is 1.
	// +kubebuilder:validation:Enum="0";"1";"1m";"1k";"1M";"1G";"1T";"1P";"1E";"1Ki";"1Mi";"1Gi";"1Ti";"1Pi";"1Ei"
	// +optional
	Divisor string `json:"divisor,omitempty"`
}

// ConnectorServiceAccountSpec configures the ServiceAccount of the connector's pod.
// +kubebuilder:validation:XValidation:rule="!has(self.create) || self.create || (has(self.name) && size(self.name) > 0)",message="serviceAccount.create: false needs serviceAccount.name"
// +kubebuilder:validation:XValidation:rule="!has(self.create) || self.create || !has(self.annotations) || size(self.annotations) == 0",message="serviceAccount.annotations has no effect with serviceAccount.create: false"
type ConnectorServiceAccountSpec struct {
	// Create set to false makes the pod use the existing ServiceAccount in name. The operator then
	// does not create, change or delete it, and the connector is Failed while it is missing.
	// Otherwise the operator creates the ServiceAccount, or takes over an existing one.
	// +kubebuilder:default=true
	// +optional
	Create *bool `json:"create,omitempty"`

	// Name is the name of the ServiceAccount. Unset, it is the connector's name.
	// +optional
	Name *string `json:"name,omitempty"`

	// Annotations are added to the ServiceAccount the operator creates (e.g. a cloud
	// workload-identity binding). They are non-sensitive routing metadata only.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ConnectorSpec defines the desired state of Connector.
// +kubebuilder:validation:XValidation:rule="!has(self.additionalPorts) || !has(self.service.port) || self.additionalPorts.all(p, p.port != self.service.port)",message="additionalPorts must not repeat the number in service.port"
type ConnectorSpec struct {
	// Image defines the container image configuration.
	// +kubebuilder:validation:XValidation:rule="has(self.repository) && has(self.tag)",message="image.repository and image.tag are required"
	Image ImageSpec `json:"image"`

	// Service defines the service configuration.
	Service ServiceSpec `json:"service"`

	// AdditionalPorts are further TCP ports of the connector, added to its container, Service and
	// NetworkPolicy. Registration, health check, probes and metrics use service.port.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q.port == p.port))",message="additionalPorts must not repeat a port number"
	// +optional
	AdditionalPorts []ConnectorPort `json:"additionalPorts,omitempty"`

	// Replicas is the number of desired replicas.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Strategy selects how a rollout replaces this connector's pods. Unset, the apps/v1
	// default RollingUpdate applies, which overlaps the old and new pod.
	// +optional
	Strategy *DeploymentStrategySpec `json:"strategy,omitempty"`

	// Resources defines the compute resource requirements.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// SecurityContext defines the security context for the connector pod.
	// +optional
	SecurityContext *SecurityContextSpec `json:"securityContext,omitempty"`

	// PodAnnotations are arbitrary annotations added to the connector pod template.
	// Useful for integrations like Vault Agent Injector, Istio sidecar injection, etc.
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// PodLabels are arbitrary labels added to the connector pod template.
	// These are merged with the operator-managed labels; operator labels take precedence.
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// CommonLabels are labels added to every object the operator creates for this connector and
	// to the pod template. Operator-managed labels, podLabels and metrics.serviceMonitor.labels
	// win; selectors are unchanged.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, size(k) <= 317 && k.indexOf('/') <= 253 && k.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$'))",message="commonLabels has an invalid label key"
	// +optional
	CommonLabels map[string]LabelValue `json:"commonLabels,omitempty"`

	// CommonAnnotations are annotations added to every object the operator creates for this
	// connector and to the pod template. Operator-managed annotations, podAnnotations and
	// serviceAccount.annotations win. Removing one removes it from the objects that already exist.
	// +kubebuilder:validation:MaxProperties=32
	// +kubebuilder:validation:XValidation:rule="self.all(k, size(k) <= 317 && k.indexOf('/') <= 253 && k.matches('^([A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?([.][A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?)*/)?([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$'))",message="commonAnnotations has an invalid annotation key"
	// +optional
	CommonAnnotations map[string]string `json:"commonAnnotations,omitempty"`

	// Probes defines the probe configuration for the connector.
	// +optional
	Probes *ProbeSpec `json:"probes,omitempty"`

	// HealthCheck sets how the operator checks the connector's dependencies beyond readiness.
	// +optional
	HealthCheck *HealthCheckSpec `json:"healthCheck,omitempty"`

	// Env defines environment variables for the connector.
	// +optional
	Env []ConnectorEnvVar `json:"env,omitempty"`

	// SecretRefs defines references to Kubernetes secrets.
	// +optional
	SecretRefs []SecretRef `json:"secretRefs,omitempty"`

	// ConfigMapRefs defines references to Kubernetes configmaps.
	// +optional
	ConfigMapRefs []ConfigMapRef `json:"configMapRefs,omitempty"`

	// Volumes defines additional volumes for the connector pod.
	// +optional
	Volumes []VolumeSpec `json:"volumes,omitempty"`

	// Lifecycle defines lifecycle management settings.
	// +optional
	Lifecycle *LifecycleSpec `json:"lifecycle,omitempty"`

	// Metrics defines the metrics configuration.
	// +optional
	Metrics *MetricsSpec `json:"metrics,omitempty"`

	// NodeSelector constrains the connector pods to nodes with matching labels —
	// e.g. nodes with reachability to an HSM or appliance network segment.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations allow the connector pods to schedule onto tainted nodes.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// InitContainers are extra init containers run before the main container (e.g.
	// wait-for-dependency). They are SCC-hardened like every other container, so a
	// user init container cannot weaken pod security. The schema is preserved
	// opaquely (x-kubernetes-preserve-unknown-fields) to keep the CRD compact; the
	// Go type stays []corev1.Container so it marshals correctly and the kubelet
	// validates it.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// Sidecars are extra containers run alongside the main container (e.g. a vault
	// agent or log shipper). They are SCC-hardened like every other container. The
	// schema is preserved opaquely for the same CRD-size reason as InitContainers.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Sidecars []corev1.Container `json:"sidecars,omitempty"`

	// Affinity sets the pod's affinity/anti-affinity and node affinity rules. The
	// schema is preserved opaquely (x-kubernetes-preserve-unknown-fields) to keep
	// the CRD compact; the apiserver/kubelet still validate it as a PodSpec field.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// ServiceAccount names and annotates the dedicated ServiceAccount the operator creates, or
	// selects an existing one that the operator leaves unchanged.
	// +optional
	ServiceAccount *ConnectorServiceAccountSpec `json:"serviceAccount,omitempty"`

	// NetworkPolicy controls the NetworkPolicy the operator renders for this connector. It admits
	// ingress to the connector's Service ports only from pods in the connector's namespace and from
	// the operator, which checks the connector's health, plus the sources in ingressFrom and, for
	// one port, in additionalPorts[].ingressFrom. Egress is not restricted. Unset, the policy is
	// rendered.
	// +optional
	NetworkPolicy *WorkloadNetworkPolicySpec `json:"networkPolicy,omitempty"`

	// Registration defines the platform registration configuration.
	// +optional
	Registration *RegistrationSpec `json:"registration,omitempty"`
}

// ConnectorStatus defines the observed state of Connector.
type ConnectorStatus struct {
	// Phase is the current phase of the Connector.
	// +optional
	Phase ConnectorPhase `json:"phase,omitempty"`

	// ObservedGeneration is the most recent generation observed.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Replicas is the total number of replicas.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// ReadyReplicas is the number of ready replicas.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// Endpoint is the service endpoint for the connector.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// CurrentImage is the currently deployed container image.
	// +optional
	CurrentImage string `json:"currentImage,omitempty"`

	// ConfigChecksum is a checksum of the current configuration.
	// +optional
	ConfigChecksum string `json:"configChecksum,omitempty"`

	// Conditions represent the latest available observations of the Connector's state.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Registration is the observed registration status.
	// +optional
	Registration *RegistrationStatus `json:"registration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Healthy",type=string,JSONPath=`.status.conditions[?(@.type=="Healthy")].status`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.endpoint`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:resource:shortName=conn
// +operator-sdk:csv:customresourcedefinitions:displayName="Connector"
// +operator-sdk:csv:customresourcedefinitions:resources={{Deployment,apps/v1},{Service,v1},{ServiceAccount,v1},{PodDisruptionBudget,policy/v1},{NetworkPolicy,networking.k8s.io/v1}}

// Connector is the Schema for the connectors API.
type Connector struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ConnectorSpec   `json:"spec,omitempty"`
	Status ConnectorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ConnectorList contains a list of Connector.
type ConnectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Connector `json:"items"`
}
