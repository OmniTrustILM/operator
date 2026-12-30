/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector_test

import (
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	testChecksum   = "chk"
	testSecretName = "my-secret"
	testCMName     = "app-config"
	testMemory128  = "128Mi"
	testVolName    = "tmp-data"
)

func TestBuildDeploymentBasic(t *testing.T) {
	conn := newTestConnector()
	replicas := int32(3)
	conn.Spec.Replicas = &replicas
	conn.Spec.Image.PullPolicy = "Always"

	dep := connector.BuildDeployment(conn, "abc123")

	assert.Equal(t, testConnectorName, dep.Name)
	assert.Equal(t, "default", dep.Namespace)
	assert.Equal(t, connector.Labels(conn), dep.Labels)
	assert.Equal(t, int32(3), *dep.Spec.Replicas)
	assert.Equal(t, connector.SelectorLabels(conn), dep.Spec.Selector.MatchLabels)

	// Pod template labels
	assert.Equal(t, connector.Labels(conn), dep.Spec.Template.Labels)

	// Checksum annotation on pod template
	assert.Equal(t, "abc123", dep.Spec.Template.Annotations[connector.ChecksumAnnotation])

	// ServiceAccountName
	assert.Equal(t, testConnectorName, dep.Spec.Template.Spec.ServiceAccountName)

	// Container
	require.Len(t, dep.Spec.Template.Spec.Containers, 1)
	c := dep.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "connector", c.Name)
	assert.Equal(t, "hub.omnitrustregistry.com/ilm/x509-compliance-provider:2.0.0", c.Image)
	assert.Equal(t, corev1.PullAlways, c.ImagePullPolicy)

	// Container port
	require.Len(t, c.Ports, 1)
	assert.Equal(t, int32(8080), c.Ports[0].ContainerPort)
	// The shared Component builder names the primary port and leaves Protocol to the
	// API default (TCP) — semantically identical to the previous explicit value.
	assert.Equal(t, "http", c.Ports[0].Name)
	assert.Equal(t, corev1.Protocol(""), c.Ports[0].Protocol)
}

func TestBuildDeploymentImageCommandArgs(t *testing.T) {
	tests := []struct {
		name        string
		command     []string
		args        []string
		wantCommand []string
		wantArgs    []string
	}{
		{
			name:        "command and args both set render on the container",
			command:     []string{"/bin/sh", "-c"},
			args:        []string{"run", "--flag"},
			wantCommand: []string{"/bin/sh", "-c"},
			wantArgs:    []string{"run", "--flag"},
		},
		{
			name:        "only command set",
			command:     []string{"/app/server"},
			wantCommand: []string{"/app/server"},
			wantArgs:    nil,
		},
		{
			name:     "only args set",
			args:     []string{"--verbose"},
			wantArgs: []string{"--verbose"},
		},
		{
			name: "neither set leaves command/args nil (image ENTRYPOINT/CMD intact)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := newTestConnector()
			conn.Spec.Image.Command = tt.command
			conn.Spec.Image.Args = tt.args

			dep := connector.BuildDeployment(conn, testChecksum)
			c := dep.Spec.Template.Spec.Containers[0]

			assert.Equal(t, tt.wantCommand, c.Command)
			assert.Equal(t, tt.wantArgs, c.Args)
		})
	}
}

func TestBuildDeploymentImageDigest(t *testing.T) {
	conn := newTestConnector()
	// Pin the image by content digest. The Connector is version-agnostic (no BOM
	// bundle), so ResolveImage composes repository@digest and ignores the tag.
	conn.Spec.Image.Digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	assert.Equal(t,
		"hub.omnitrustregistry.com/ilm/x509-compliance-provider@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		c.Image,
		"digest must pin the image as repository@digest, ignoring the tag",
	)
}

func TestBuildDeploymentProbes(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Probes = &otilmv1alpha1.ProbeSpec{
		Liveness: &otilmv1alpha1.ProbeConfig{
			Path:                "/healthz",
			InitialDelaySeconds: 30,
			PeriodSeconds:       20,
			FailureThreshold:    5,
		},
		Readiness: &otilmv1alpha1.ProbeConfig{
			Path:                "/ready",
			InitialDelaySeconds: 10,
			PeriodSeconds:       15,
			FailureThreshold:    2,
		},
		Startup: &otilmv1alpha1.ProbeConfig{
			Path:             "/started",
			PeriodSeconds:    5,
			FailureThreshold: 30,
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Liveness
	require.NotNil(t, c.LivenessProbe)
	assert.Equal(t, "/healthz", c.LivenessProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.LivenessProbe.HTTPGet.Port)
	assert.Equal(t, int32(30), c.LivenessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(20), c.LivenessProbe.PeriodSeconds)
	assert.Equal(t, int32(5), c.LivenessProbe.FailureThreshold)

	// Readiness
	require.NotNil(t, c.ReadinessProbe)
	assert.Equal(t, "/ready", c.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.ReadinessProbe.HTTPGet.Port)
	assert.Equal(t, int32(10), c.ReadinessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(15), c.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, int32(2), c.ReadinessProbe.FailureThreshold)

	// Startup
	require.NotNil(t, c.StartupProbe)
	assert.Equal(t, "/started", c.StartupProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.StartupProbe.HTTPGet.Port)
	assert.Equal(t, int32(5), c.StartupProbe.PeriodSeconds)
	assert.Equal(t, int32(30), c.StartupProbe.FailureThreshold)
}

func TestBuildDeploymentDefaultProbes(t *testing.T) {
	conn := newTestConnector()
	// Probes is nil by default

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Default liveness
	require.NotNil(t, c.LivenessProbe)
	assert.Equal(t, "/v2/health/liveness", c.LivenessProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.LivenessProbe.HTTPGet.Port)
	assert.Equal(t, int32(15), c.LivenessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(10), c.LivenessProbe.PeriodSeconds)
	assert.Equal(t, int32(3), c.LivenessProbe.FailureThreshold)

	// Default readiness
	require.NotNil(t, c.ReadinessProbe)
	assert.Equal(t, "/v2/health/readiness", c.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.ReadinessProbe.HTTPGet.Port)
	assert.Equal(t, int32(5), c.ReadinessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(10), c.ReadinessProbe.PeriodSeconds)
	assert.Equal(t, int32(3), c.ReadinessProbe.FailureThreshold)

	// Default startup
	require.NotNil(t, c.StartupProbe)
	assert.Equal(t, "/v2/health/liveness", c.StartupProbe.HTTPGet.Path)
	assert.Equal(t, intstr.FromInt32(8080), c.StartupProbe.HTTPGet.Port)
	assert.Equal(t, int32(0), c.StartupProbe.InitialDelaySeconds)
	assert.Equal(t, int32(10), c.StartupProbe.PeriodSeconds)
	assert.Equal(t, int32(45), c.StartupProbe.FailureThreshold)
}

func TestBuildDeploymentProbeEmptyPath(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Probes = &otilmv1alpha1.ProbeSpec{
		Liveness: &otilmv1alpha1.ProbeConfig{
			Path:             "",
			PeriodSeconds:    10,
			FailureThreshold: 3,
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Empty path should result in nil probe
	assert.Nil(t, c.LivenessProbe, "expected nil liveness probe when path is empty")
	// Readiness and startup should still get defaults
	require.NotNil(t, c.ReadinessProbe)
	require.NotNil(t, c.StartupProbe)
}

func TestBuildDeploymentEnvVars(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Env = []otilmv1alpha1.ConnectorEnvVar{
		{Name: "FOO", Value: "bar"},
		{Name: "DB_HOST", Value: "localhost"},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Find the inline env vars
	envMap := make(map[string]string)
	for _, e := range c.Env {
		if e.ValueFrom == nil {
			envMap[e.Name] = e.Value
		}
	}
	assert.Equal(t, "bar", envMap["FOO"])
	assert.Equal(t, "localhost", envMap["DB_HOST"])
}

// TestBuildDeploymentKeepsDuplicateEnvNames asserts that every env entry of the CR renders, in order,
// when two of them share a name. The Connector controller applies its Deployment with CreateOrUpdate,
// which accepts a duplicate name, and Kubernetes expands $(VAR) references in list order: B reads
// "one" here, where dropping the first A would leave B before any A and give it the literal "$(A)".
func TestBuildDeploymentKeepsDuplicateEnvNames(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Env = []otilmv1alpha1.ConnectorEnvVar{
		{Name: "A", Value: "one"},
		{Name: "B", Value: "$(A)"},
		{Name: "A", Value: "two"},
	}

	c := connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.Containers[0]

	assert.Equal(t, []corev1.EnvVar{
		{Name: "A", Value: "one"},
		{Name: "B", Value: "$(A)"},
		{Name: "A", Value: "two"},
	}, c.Env)
}

func TestBuildDeploymentEnvValueFrom(t *testing.T) {
	conn := newTestConnector()
	fromSecret := "POD_IP"
	conn.Spec.Env = []otilmv1alpha1.ConnectorEnvVar{
		{Name: "POD_IP", ValueFrom: &otilmv1alpha1.ConnectorEnvVarSource{
			FieldRef: &otilmv1alpha1.ConnectorFieldRef{FieldPath: "status.podIP"},
		}},
		{Name: "URL", Value: "http://$(POD_IP)"},
		{Name: "", Value: "dropped"},
		{Name: "CPU", ValueFrom: &otilmv1alpha1.ConnectorEnvVarSource{
			ResourceFieldRef: &otilmv1alpha1.ConnectorResourceFieldRef{Resource: "limits.cpu"},
		}},
		{Name: "MEMORY", ValueFrom: &otilmv1alpha1.ConnectorEnvVarSource{
			ResourceFieldRef: &otilmv1alpha1.ConnectorResourceFieldRef{Resource: "limits.memory", Divisor: "1Mi"},
		}},
		{Name: "NONE", ValueFrom: &otilmv1alpha1.ConnectorEnvVarSource{}},
	}
	conn.Spec.SecretRefs = []otilmv1alpha1.SecretRef{{
		Name: testSecretName,
		Type: otilmv1alpha1.RefTypeEnv,
		Keys: []otilmv1alpha1.RefKeyMapping{{SecretKey: "ip", EnvVar: &fromSecret}},
	}}

	env := connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.Containers[0].Env

	require.Len(t, env, 6)
	assert.Equal(t, []corev1.EnvVar{
		{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.podIP"}}},
		{Name: "URL", Value: "http://$(POD_IP)"},
		{Name: "CPU", ValueFrom: &corev1.EnvVarSource{ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: "limits.cpu"}}},
		{Name: "MEMORY", ValueFrom: &corev1.EnvVarSource{ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: "limits.memory", Divisor: resource.MustParse("1Mi")}}},
		{Name: "NONE"},
	}, env[:5])
	assert.Equal(t, "POD_IP", env[5].Name, "the keyed reference comes last, so it wins")
	assert.NotNil(t, env[5].ValueFrom.SecretKeyRef)
}

func TestBuildDeploymentSecretRefEnv(t *testing.T) {
	conn := newTestConnector()
	envVarName := "DB_PASSWORD"
	conn.Spec.SecretRefs = []otilmv1alpha1.SecretRef{
		{
			Name: testSecretName,
			Type: otilmv1alpha1.RefTypeEnv,
			Keys: []otilmv1alpha1.RefKeyMapping{
				{
					SecretKey: "password",
					EnvVar:    &envVarName,
				},
			},
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Find env var with ValueFrom
	var found *corev1.EnvVar
	for i := range c.Env {
		if c.Env[i].Name == "DB_PASSWORD" {
			found = &c.Env[i]
			break
		}
	}
	require.NotNil(t, found, "expected env var DB_PASSWORD")
	require.NotNil(t, found.ValueFrom)
	require.NotNil(t, found.ValueFrom.SecretKeyRef)
	assert.Equal(t, testSecretName, found.ValueFrom.SecretKeyRef.Name)
	assert.Equal(t, "password", found.ValueFrom.SecretKeyRef.Key)
}

func TestBuildDeploymentSecretRefEnvAllKeys(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.SecretRefs = []otilmv1alpha1.SecretRef{
		{
			Name: testSecretName,
			Type: otilmv1alpha1.RefTypeEnv,
			// No keys → envFrom
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	require.Len(t, c.EnvFrom, 1)
	require.NotNil(t, c.EnvFrom[0].SecretRef)
	assert.Equal(t, testSecretName, c.EnvFrom[0].SecretRef.Name)
}

func TestBuildDeploymentSecretRefVolume(t *testing.T) {
	conn := newTestConnector()
	mountPath := "/etc/secret"
	path1 := "cert.pem"
	conn.Spec.SecretRefs = []otilmv1alpha1.SecretRef{
		{
			Name:      "tls-secret",
			Type:      otilmv1alpha1.RefTypeVolume,
			MountPath: &mountPath,
			Keys: []otilmv1alpha1.RefKeyMapping{
				{
					SecretKey: "tls.crt",
					Path:      &path1,
				},
			},
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec
	c := podSpec.Containers[0]

	// Volume
	var vol *corev1.Volume
	for i := range podSpec.Volumes {
		if podSpec.Volumes[i].Name == "secret-tls-secret" {
			vol = &podSpec.Volumes[i]
			break
		}
	}
	require.NotNil(t, vol, "expected volume secret-tls-secret")
	require.NotNil(t, vol.Secret)
	assert.Equal(t, "tls-secret", vol.Secret.SecretName)
	require.Len(t, vol.Secret.Items, 1)
	assert.Equal(t, "tls.crt", vol.Secret.Items[0].Key)
	assert.Equal(t, "cert.pem", vol.Secret.Items[0].Path)

	// VolumeMount
	var vm *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == "secret-tls-secret" {
			vm = &c.VolumeMounts[i]
			break
		}
	}
	require.NotNil(t, vm, "expected volume mount secret-tls-secret")
	assert.Equal(t, "/etc/secret", vm.MountPath)
	assert.True(t, vm.ReadOnly)
}

func TestBuildDeploymentConfigMapRefEnv(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.ConfigMapRefs = []otilmv1alpha1.ConfigMapRef{
		{
			Name: testCMName,
			Type: otilmv1alpha1.RefTypeEnv,
			// No keys → envFrom
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	// Should have an envFrom with configMapRef
	var found bool
	for _, ef := range c.EnvFrom {
		if ef.ConfigMapRef != nil && ef.ConfigMapRef.Name == testCMName {
			found = true
			break
		}
	}
	assert.True(t, found, "expected envFrom with configMapRef app-config")
}

func TestBuildDeploymentConfigMapRefVolume(t *testing.T) {
	conn := newTestConnector()
	mountPath := "/etc/config"
	conn.Spec.ConfigMapRefs = []otilmv1alpha1.ConfigMapRef{
		{
			Name:      testCMName,
			Type:      otilmv1alpha1.RefTypeVolume,
			MountPath: &mountPath,
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec
	c := podSpec.Containers[0]

	// Volume
	var vol *corev1.Volume
	for i := range podSpec.Volumes {
		if podSpec.Volumes[i].Name == "configmap-app-config" {
			vol = &podSpec.Volumes[i]
			break
		}
	}
	require.NotNil(t, vol, "expected volume configmap-app-config")
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, testCMName, vol.ConfigMap.Name)

	// VolumeMount
	var vm *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == "configmap-app-config" {
			vm = &c.VolumeMounts[i]
			break
		}
	}
	require.NotNil(t, vm, "expected volume mount configmap-app-config")
	assert.Equal(t, "/etc/config", vm.MountPath)
	assert.True(t, vm.ReadOnly)
}

func TestBuildDeploymentEphemeralVolumes(t *testing.T) {
	conn := newTestConnector()
	medium := "Memory"
	sizeLimit := testMemory128
	conn.Spec.Volumes = []otilmv1alpha1.VolumeSpec{
		{
			Name:      testVolName,
			MountPath: "/tmp",
			EmptyDir: &otilmv1alpha1.EmptyDirSpec{
				Medium:    &medium,
				SizeLimit: &sizeLimit,
			},
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec
	c := podSpec.Containers[0]

	// Volume
	var vol *corev1.Volume
	for i := range podSpec.Volumes {
		if podSpec.Volumes[i].Name == testVolName {
			vol = &podSpec.Volumes[i]
			break
		}
	}
	require.NotNil(t, vol, "expected volume tmp-data")
	require.NotNil(t, vol.EmptyDir)
	assert.Equal(t, corev1.StorageMediumMemory, vol.EmptyDir.Medium)
	expectedSize := resource.MustParse(testMemory128)
	assert.True(t, expectedSize.Equal(*vol.EmptyDir.SizeLimit))

	// VolumeMount
	var vm *corev1.VolumeMount
	for i := range c.VolumeMounts {
		if c.VolumeMounts[i].Name == testVolName {
			vm = &c.VolumeMounts[i]
			break
		}
	}
	require.NotNil(t, vm, "expected volume mount tmp-data")
	assert.Equal(t, "/tmp", vm.MountPath)
}

func TestBuildDeploymentFSGroup(t *testing.T) {
	t.Run("unset leaves the pod without one", func(t *testing.T) {
		dep := connector.BuildDeployment(newTestConnector(), testChecksum)

		assert.Nil(t, dep.Spec.Template.Spec.SecurityContext.FSGroup)
	})

	t.Run("a CR value reaches the pod", func(t *testing.T) {
		conn := newTestConnector()
		conn.Spec.SecurityContext = &otilmv1alpha1.SecurityContextSpec{FSGroup: ptr.To(int64(10001))}

		dep := connector.BuildDeployment(conn, testChecksum)

		podSC := dep.Spec.Template.Spec.SecurityContext
		require.NotNil(t, podSC.FSGroup)
		assert.Equal(t, int64(10001), *podSC.FSGroup, "the sidecar contract's group must own the mounted volumes")
		assert.Nil(t, podSC.RunAsUser, "restricted-v2 still assigns the UID")
	})
}

func TestBuildDeploymentClaimVolume(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Volumes = []otilmv1alpha1.VolumeSpec{{
		Name:                  testHSMState,
		MountPath:             "/var/lib/hsm-state",
		PersistentVolumeClaim: &otilmv1alpha1.PVCSpec{ClaimName: testHSMState},
	}}

	dep := connector.BuildDeployment(conn, testChecksum)

	var vol *corev1.Volume
	for i := range dep.Spec.Template.Spec.Volumes {
		if dep.Spec.Template.Spec.Volumes[i].Name == testHSMState {
			vol = &dep.Spec.Template.Spec.Volumes[i]
		}
	}
	require.NotNil(t, vol, "the claim volume must reach the pod so a sidecar can mount it by name")
	require.NotNil(t, vol.PersistentVolumeClaim)
	assert.Equal(t, testHSMState, vol.PersistentVolumeClaim.ClaimName)
	assert.Nil(t, vol.EmptyDir)
}

func TestBuildDeploymentSecurityContext(t *testing.T) {
	conn := newTestConnector()
	runAsNonRoot := false
	readOnly := false
	conn.Spec.SecurityContext = &otilmv1alpha1.SecurityContextSpec{
		RunAsNonRoot:           &runAsNonRoot,
		ReadOnlyRootFilesystem: &readOnly,
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	require.NotNil(t, c.SecurityContext)
	// RunAsNonRoot is FORCED true by the shared SCC hardening: a CR override can no
	// longer weaken the restricted-v2 contract (matches the platform components).
	assert.Equal(t, true, *c.SecurityContext.RunAsNonRoot)
	// ReadOnlyRootFilesystem stays a per-workload runtime decision — override honored.
	assert.Equal(t, false, *c.SecurityContext.ReadOnlyRootFilesystem)
	// Hardened fields are always set regardless of spec overrides.
	require.NotNil(t, c.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, false, *c.SecurityContext.AllowPrivilegeEscalation)
	require.NotNil(t, c.SecurityContext.Capabilities)
	assert.Equal(t, []corev1.Capability{"ALL"}, c.SecurityContext.Capabilities.Drop)
	require.NotNil(t, c.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, c.SecurityContext.SeccompProfile.Type)
}

func TestBuildDeploymentDefaultSecurityContext(t *testing.T) {
	conn := newTestConnector()
	// SecurityContext is nil

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	require.NotNil(t, c.SecurityContext)
	assert.Equal(t, true, *c.SecurityContext.RunAsNonRoot)
	assert.Equal(t, true, *c.SecurityContext.ReadOnlyRootFilesystem)
	require.NotNil(t, c.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, false, *c.SecurityContext.AllowPrivilegeEscalation)
	require.NotNil(t, c.SecurityContext.Capabilities)
	assert.Equal(t, []corev1.Capability{"ALL"}, c.SecurityContext.Capabilities.Drop)
	require.NotNil(t, c.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, c.SecurityContext.SeccompProfile.Type)
}

func TestBuildDeploymentResources(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse(testMemory128),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	c := dep.Spec.Template.Spec.Containers[0]

	assert.True(t, c.Resources.Requests.Cpu().Equal(resource.MustParse("100m")))
	assert.True(t, c.Resources.Requests.Memory().Equal(resource.MustParse(testMemory128)))
	assert.True(t, c.Resources.Limits.Cpu().Equal(resource.MustParse("500m")))
	assert.True(t, c.Resources.Limits.Memory().Equal(resource.MustParse("512Mi")))
}

func TestBuildDeploymentImagePullSecrets(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Image.PullSecrets = []string{"regcred", "another-secret"}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec

	require.Len(t, podSpec.ImagePullSecrets, 2)
	assert.Equal(t, "regcred", podSpec.ImagePullSecrets[0].Name)
	assert.Equal(t, "another-secret", podSpec.ImagePullSecrets[1].Name)
}

func TestBuildDeploymentGracePeriod(t *testing.T) {
	conn := newTestConnector()
	grace := int64(60)
	conn.Spec.Lifecycle = &otilmv1alpha1.LifecycleSpec{
		TerminationGracePeriodSeconds: &grace,
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec

	require.NotNil(t, podSpec.TerminationGracePeriodSeconds)
	assert.Equal(t, int64(60), *podSpec.TerminationGracePeriodSeconds)
}

func TestBuildDeploymentPodAnnotations(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.PodAnnotations = map[string]string{
		"vault.hashicorp.com/agent-inject": "true",
		"custom":                           "value",
	}

	dep := connector.BuildDeployment(conn, "abc123")
	annotations := dep.Spec.Template.Annotations

	assert.Equal(t, "true", annotations["vault.hashicorp.com/agent-inject"])
	assert.Equal(t, "value", annotations["custom"])
	assert.Equal(t, "abc123", annotations[connector.ChecksumAnnotation])
}

func TestBuildDeploymentPodAnnotationsChecksumPrecedence(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.PodAnnotations = map[string]string{
		connector.ChecksumAnnotation: "user-value",
	}

	dep := connector.BuildDeployment(conn, "real-checksum")
	annotations := dep.Spec.Template.Annotations

	assert.Equal(t, "real-checksum", annotations[connector.ChecksumAnnotation])
}

func TestBuildDeploymentPodLabels(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.PodLabels = map[string]string{
		"team":                   "platform",
		"app.kubernetes.io/name": "override-attempt",
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podLabels := dep.Spec.Template.Labels

	// User label should appear
	assert.Equal(t, "platform", podLabels["team"])
	// Operator label takes precedence over user-provided override
	assert.Equal(t, testConnectorName, podLabels["app.kubernetes.io/name"])
}

func TestBuildDeploymentSchedulingSidecarsAndSA(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.NodeSelector = map[string]string{"hsm-zone": "a"}
	conn.Spec.Tolerations = []corev1.Toleration{{Key: "hsm", Operator: corev1.TolerationOpExists}}
	conn.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}
	conn.Spec.InitContainers = []corev1.Container{{Name: "wait-for-hsm", Image: "busybox"}}
	conn.Spec.Sidecars = []corev1.Container{{
		Name:  "vault-agent",
		Image: "vault:1.17",
		SecurityContext: &corev1.SecurityContext{
			Privileged: ptr.To(true), // must be forced back off by hardening
		},
	}}
	saName := "kms-identity"
	conn.Spec.ServiceAccount = &otilmv1alpha1.ConnectorServiceAccountSpec{
		Name:        &saName,
		Annotations: map[string]string{"iam.gke.io/gcp-service-account": "kms@proj.iam"},
	}

	dep := connector.BuildDeployment(conn, testChecksum)
	podSpec := dep.Spec.Template.Spec

	assert.Equal(t, "a", podSpec.NodeSelector["hsm-zone"])
	require.Len(t, podSpec.Tolerations, 1)
	assert.NotNil(t, podSpec.Affinity.PodAntiAffinity)
	assert.Equal(t, saName, podSpec.ServiceAccountName)

	require.Len(t, podSpec.InitContainers, 1)
	assert.True(t, *podSpec.InitContainers[0].SecurityContext.RunAsNonRoot, "init containers are SCC-hardened")

	require.Len(t, podSpec.Containers, 2)
	sidecar := podSpec.Containers[1]
	assert.Equal(t, "vault-agent", sidecar.Name)
	assert.False(t, *sidecar.SecurityContext.Privileged, "a privileged sidecar must be forced back off")
	assert.True(t, *sidecar.SecurityContext.RunAsNonRoot)

	sa := connector.BuildServiceAccount(conn)
	assert.Equal(t, saName, sa.Name)
	assert.Equal(t, "kms@proj.iam", sa.Annotations["iam.gke.io/gcp-service-account"])
}

func TestBuildDeploymentStrategy(t *testing.T) {
	t.Run("unset renders the apps/v1 default", func(t *testing.T) {
		dep := connector.BuildDeployment(newTestConnector(), testChecksum)

		assert.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, dep.Spec.Strategy.Type)
		require.NotNil(t, dep.Spec.Strategy.RollingUpdate)
		assert.Equal(t, intstr.FromString("25%"), *dep.Spec.Strategy.RollingUpdate.MaxSurge)
		assert.Equal(t, intstr.FromString("25%"), *dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	})

	t.Run("Recreate reaches the Deployment", func(t *testing.T) {
		conn := newTestConnector()
		conn.Spec.Strategy = &otilmv1alpha1.DeploymentStrategySpec{Type: "Recreate"}

		dep := connector.BuildDeployment(conn, testChecksum)

		assert.Equal(t, appsv1.RecreateDeploymentStrategyType, dep.Spec.Strategy.Type,
			"a single-writer connector must never overlap two pods on one token")
	})

	t.Run("zero surge renders with maxUnavailable 1", func(t *testing.T) {
		conn := newTestConnector()
		surge := intstr.FromInt32(0)
		conn.Spec.Strategy = &otilmv1alpha1.DeploymentStrategySpec{
			Type:          "RollingUpdate",
			RollingUpdate: &otilmv1alpha1.RollingUpdateSpec{MaxSurge: &surge},
		}

		dep := connector.BuildDeployment(conn, testChecksum)

		require.NotNil(t, dep.Spec.Strategy.RollingUpdate)
		assert.Equal(t, intstr.FromInt32(0), *dep.Spec.Strategy.RollingUpdate.MaxSurge)
		assert.Equal(t, intstr.FromInt32(1), *dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	})
}

func TestBuildDeploymentProbeTimeout(t *testing.T) {
	c := connector.BuildDeployment(newTestConnector(), testChecksum).Spec.Template.Spec.Containers[0]
	assert.Zero(t, c.LivenessProbe.TimeoutSeconds, "unset leaves the Kubernetes default")

	conn := newTestConnector()
	probe := &otilmv1alpha1.ProbeConfig{Path: "/health", TimeoutSeconds: 5}
	conn.Spec.Probes = &otilmv1alpha1.ProbeSpec{Liveness: probe, Readiness: probe, Startup: probe}

	c = connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.Containers[0]
	for _, p := range []*corev1.Probe{c.LivenessProbe, c.ReadinessProbe, c.StartupProbe} {
		require.NotNil(t, p)
		assert.Equal(t, int32(5), p.TimeoutSeconds)
	}
}

func TestBuildDeploymentRunAsUserAndGroup(t *testing.T) {
	podSC := connector.BuildDeployment(newTestConnector(), testChecksum).Spec.Template.Spec.SecurityContext
	assert.Nil(t, podSC.RunAsUser)
	assert.Nil(t, podSC.RunAsGroup)

	conn := newTestConnector()
	conn.Spec.SecurityContext = &otilmv1alpha1.SecurityContextSpec{RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(0))}

	podSC = connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.SecurityContext
	assert.Equal(t, ptr.To(int64(10001)), podSC.RunAsUser)
	assert.Equal(t, ptr.To(int64(0)), podSC.RunAsGroup)
}
