/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
)

// BuildDeployment constructs a Deployment for the given Connector by composing the
// shared Component render model (the CLAUDE.md per-kind pattern): pod+container SCC
// hardening, env/volume projection, and the workload shape all come from
// internal/builder/common, so hardening fixes land on every Kind at once.
func BuildDeployment(conn *otilmv1alpha1.Connector, configChecksum string) *appsv1.Deployment {
	return common.BuildDeployment(component(conn, configChecksum))
}

// component assembles the render-ready Component for a Connector. The historical
// per-kind label/selector scheme is preserved via the override fields — a deployed
// Connector's .spec.selector is immutable — and the Service port shape is passed
// verbatim so live Services stay byte-identical.
//
// SCC note: the user SecurityContextSpec's ReadOnlyRootFilesystem is honored (a
// runtime decision), but RunAsNonRoot is FORCED true by the shared hardening — a CR
// can no longer weaken the restricted-v2 contract, matching the platform components.
func component(conn *otilmv1alpha1.Connector, configChecksum string) common.Component {
	// nil bundleLookup: Connector is version-agnostic (no BOM bundle); its image comes
	// wholly from conn.Spec.Image, so there is no bundle default to fall back to.
	image, pullPolicy := common.ResolveImage(nil, "", otilmv1alpha1.ImageSpec{}, conn.Spec.Image)
	port := conn.Spec.Service.Port

	// Keyed secret/configmap refs render via the shared CRD-agnostic projection and follow
	// spec.env, so a user keyed ref wins on a duplicate name — Kubernetes container env is
	// last-duplicate-wins.
	extraEnv := buildEnv(conn.Spec.Env)
	var envFrom []corev1.EnvFromSource
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	for i := range conn.Spec.SecretRefs {
		b := common.BuildSecretRef(&conn.Spec.SecretRefs[i])
		extraEnv = append(extraEnv, b.Env...)
		envFrom = append(envFrom, b.EnvFrom...)
		volumes = append(volumes, b.Volumes...)
		volumeMounts = append(volumeMounts, b.VolumeMounts...)
	}
	for i := range conn.Spec.ConfigMapRefs {
		b := common.BuildConfigMapRef(&conn.Spec.ConfigMapRefs[i])
		extraEnv = append(extraEnv, b.Env...)
		envFrom = append(envFrom, b.EnvFrom...)
		volumes = append(volumes, b.Volumes...)
		volumeMounts = append(volumeMounts, b.VolumeMounts...)
	}
	for _, v := range conn.Spec.Volumes {
		vol, vm := common.BuildVolume(v)
		volumes = append(volumes, vol)
		volumeMounts = append(volumeMounts, vm)
	}

	replicas := int32(1)
	if conn.Spec.Replicas != nil {
		replicas = *conn.Spec.Replicas
	}

	// Merge user-provided pod annotations with the checksum annotation.
	// The checksum annotation takes precedence over user-provided values.
	podAnnotations := make(map[string]string, len(conn.Spec.PodAnnotations)+1)
	for k, v := range conn.Spec.PodAnnotations {
		podAnnotations[k] = v
	}
	podAnnotations[ChecksumAnnotation] = configChecksum

	// Read-only root is a per-workload runtime decision: default true, user override honored.
	roRoot := true
	if conn.Spec.SecurityContext != nil && conn.Spec.SecurityContext.ReadOnlyRootFilesystem != nil {
		roRoot = *conn.Spec.SecurityContext.ReadOnlyRootFilesystem
	}

	c := common.Component{
		Name:          ChildResourceName(conn),
		ContainerName: "connector",
		Instance:      conn.Name,
		Namespace:     conn.Namespace,
		Image:         image,
		PullPolicy:    pullPolicy,
		PullSecrets:   conn.Spec.Image.PullSecrets,
		Replicas:      replicas,
		Port:          port,
		ServiceType:   corev1.ServiceType(conn.Spec.Service.Type),
		ServicePorts:  []corev1.ServicePort{servicePort("http", port)},
		ExtraEnv:      extraEnv,
		EnvFrom:       envFrom,
		Probes: common.Probes{
			Liveness:  buildProbe(conn, livenessProbe, port),
			Readiness: buildProbe(conn, readinessProbe, port),
			Startup:   buildProbe(conn, startupProbe, port),
		},
		Volumes:                volumes,
		VolumeMounts:           volumeMounts,
		Command:                conn.Spec.Image.Command,
		Args:                   conn.Spec.Image.Args,
		ReadOnlyRootFilesystem: &roRoot,
		NodeSelector:           conn.Spec.NodeSelector,
		Tolerations:            conn.Spec.Tolerations,
		PodAnnotations:         podAnnotations,
		PodLabels:              conn.Spec.PodLabels,
		LabelsOverride:         Labels(conn),
		SelectorLabelsOverride: SelectorLabels(conn),
	}
	for _, p := range conn.Spec.AdditionalPorts {
		c.ServicePorts = append(c.ServicePorts, servicePort(p.Name, p.Port))
		c.AdditionalPorts = append(c.AdditionalPorts, corev1.ContainerPort{
			Name:          p.Name,
			ContainerPort: p.Port,
			Protocol:      corev1.ProtocolTCP,
		})
	}
	if conn.Spec.Resources != nil {
		c.Resources = *conn.Spec.Resources
	}
	if conn.Spec.Lifecycle != nil {
		c.TerminationGracePeriodSeconds = conn.Spec.Lifecycle.TerminationGracePeriodSeconds
	}
	// An unset strategy renders the apps/v1 default, so removing spec.strategy resets the live one.
	strategy := conn.Spec.Strategy
	if strategy == nil {
		strategy = &otilmv1alpha1.DeploymentStrategySpec{Type: string(appsv1.RollingUpdateDeploymentStrategyType)}
	}
	c.Strategy = common.BuildDeploymentStrategy(strategy)
	if conn.Spec.SecurityContext != nil {
		c.FSGroup = conn.Spec.SecurityContext.FSGroup
		c.RunAsUser = conn.Spec.SecurityContext.RunAsUser
		c.RunAsGroup = conn.Spec.SecurityContext.RunAsGroup
	}
	c.InitContainers = conn.Spec.InitContainers
	c.Sidecars = conn.Spec.Sidecars
	c.Affinity = conn.Spec.Affinity
	if conn.Spec.ServiceAccount != nil {
		if conn.Spec.ServiceAccount.Name != nil {
			c.ServiceAccountName = *conn.Spec.ServiceAccount.Name
		}
		c.ServiceAccountAnnotations = conn.Spec.ServiceAccount.Annotations
	}
	return c
}

func servicePort(name string, port int32) corev1.ServicePort {
	return corev1.ServicePort{
		Name:       name,
		Port:       port,
		TargetPort: intstr.FromInt32(port),
		Protocol:   corev1.ProtocolTCP,
	}
}

// buildEnv renders spec.env in its order, which decides what a $(VAR) reference can see. An entry
// without a name is dropped, as the shared builder does.
func buildEnv(entries []otilmv1alpha1.ConnectorEnvVar) []corev1.EnvVar {
	env := make([]corev1.EnvVar, 0, len(entries))
	for _, e := range entries {
		if e.Name == "" {
			continue
		}
		env = append(env, corev1.EnvVar{Name: e.Name, Value: e.Value, ValueFrom: buildEnvSource(e.ValueFrom)})
	}
	return env
}

func buildEnvSource(source *otilmv1alpha1.ConnectorEnvVarSource) *corev1.EnvVarSource {
	switch {
	case source == nil:
		return nil
	case source.FieldRef != nil:
		return &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{
			APIVersion: "v1",
			FieldPath:  source.FieldRef.FieldPath,
		}}
	case source.ResourceFieldRef != nil:
		selector := &corev1.ResourceFieldSelector{Resource: source.ResourceFieldRef.Resource}
		if divisor := source.ResourceFieldRef.Divisor; divisor != "" {
			// The CRD admits only valid quantities here.
			selector.Divisor = resource.MustParse(divisor)
		}
		return &corev1.EnvVarSource{ResourceFieldRef: selector}
	default:
		return nil
	}
}

type probeType int

const (
	livenessProbe probeType = iota
	readinessProbe
	startupProbe
)

func buildProbe(conn *otilmv1alpha1.Connector, pt probeType, port int32) *corev1.Probe {
	var cfg *otilmv1alpha1.ProbeConfig

	if conn.Spec.Probes != nil {
		switch pt {
		case livenessProbe:
			cfg = conn.Spec.Probes.Liveness
		case readinessProbe:
			cfg = conn.Spec.Probes.Readiness
		case startupProbe:
			cfg = conn.Spec.Probes.Startup
		}
	}

	// Use defaults if no explicit config
	if cfg == nil {
		cfg = defaultProbeConfig(pt)
	}

	// Skip the probe if the path is empty
	if cfg.Path == "" {
		return nil
	}

	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: cfg.Path,
				Port: intstr.FromInt32(port),
			},
		},
		InitialDelaySeconds: cfg.InitialDelaySeconds,
		PeriodSeconds:       cfg.PeriodSeconds,
		FailureThreshold:    cfg.FailureThreshold,
		TimeoutSeconds:      cfg.TimeoutSeconds,
	}
}

func defaultProbeConfig(pt probeType) *otilmv1alpha1.ProbeConfig {
	switch pt {
	case livenessProbe:
		return &otilmv1alpha1.ProbeConfig{
			Path:                "/v2/health/liveness",
			InitialDelaySeconds: 15,
			PeriodSeconds:       10,
			FailureThreshold:    3,
		}
	case readinessProbe:
		return &otilmv1alpha1.ProbeConfig{
			Path:                "/v2/health/readiness",
			InitialDelaySeconds: 5,
			PeriodSeconds:       10,
			FailureThreshold:    3,
		}
	case startupProbe:
		return &otilmv1alpha1.ProbeConfig{
			Path:             "/v2/health/liveness",
			PeriodSeconds:    10,
			FailureThreshold: 45,
		}
	default:
		return &otilmv1alpha1.ProbeConfig{}
	}
}
