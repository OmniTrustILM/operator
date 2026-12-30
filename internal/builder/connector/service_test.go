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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestBuildService(t *testing.T) {
	conn := newTestConnector()
	svc := connector.BuildService(conn)

	assert.Equal(t, testConnectorName, svc.Name)
	assert.Equal(t, "default", svc.Namespace)
	assert.Equal(t, corev1.ServiceTypeClusterIP, svc.Spec.Type)

	assert.Equal(t, connector.SelectorLabels(conn), svc.Spec.Selector)
	assert.Equal(t, connector.Labels(conn), svc.Labels)

	assert.Len(t, svc.Spec.Ports, 1)
	port := svc.Spec.Ports[0]
	assert.Equal(t, "http", port.Name)
	assert.Equal(t, int32(8080), port.Port)
	assert.Equal(t, intstr.FromInt32(8080), port.TargetPort)
	assert.Equal(t, corev1.ProtocolTCP, port.Protocol)
}

func TestBuildServiceCustomPort(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.Service = otilmv1alpha1.ServiceSpec{
		Port: 9090,
		Type: "NodePort",
	}

	svc := connector.BuildService(conn)

	assert.Equal(t, corev1.ServiceTypeNodePort, svc.Spec.Type)

	assert.Len(t, svc.Spec.Ports, 1)
	port := svc.Spec.Ports[0]
	assert.Equal(t, "http", port.Name)
	assert.Equal(t, int32(9090), port.Port)
	assert.Equal(t, intstr.FromInt32(9090), port.TargetPort)
	assert.Equal(t, corev1.ProtocolTCP, port.Protocol)
}

func TestAdditionalPorts(t *testing.T) {
	conn := newTestConnector()
	conn.Spec.AdditionalPorts = []otilmv1alpha1.ConnectorPort{{Name: "callback", Port: 9090}}

	assert.Equal(t, []corev1.ServicePort{
		{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080), Protocol: corev1.ProtocolTCP},
		{Name: "callback", Port: 9090, TargetPort: intstr.FromInt32(9090), Protocol: corev1.ProtocolTCP},
	}, connector.BuildService(conn).Spec.Ports)

	container := connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.Containers[0]
	assert.Equal(t, []corev1.ContainerPort{
		{Name: "http", ContainerPort: 8080},
		{Name: "callback", ContainerPort: 9090, Protocol: corev1.ProtocolTCP},
	}, container.Ports)
	assert.Equal(t, intstr.FromInt32(8080), container.ReadinessProbe.HTTPGet.Port)
	assert.Contains(t, connector.ServiceEndpoint(conn), ":8080")
}
