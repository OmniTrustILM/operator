package platform

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

// poolerOnePerNodeAffinity is the placement a multi-node install uses: one pooler pod per node.
func poolerOnePerNodeAffinity() *corev1.Affinity {
	return &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey: "kubernetes.io/hostname",
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"cnpg.io/poolerName": "ilm-db-pooler"},
				},
			}},
		},
	}
}

// poolerNoSurgeStrategy is the rollout a one-pod-per-node pooler needs on as many nodes as pods.
func poolerNoSurgeStrategy() *otilmv1alpha1.DeploymentStrategySpec {
	zero := intstr.FromInt32(0)
	return &otilmv1alpha1.DeploymentStrategySpec{
		Type:          "RollingUpdate",
		RollingUpdate: &otilmv1alpha1.RollingUpdateSpec{MaxSurge: &zero},
	}
}

// renderPooler renders the managed pooler for a pgBouncer block.
func renderPooler(t *testing.T, pb *otilmv1alpha1.PgBouncerSpec) *unstructured.Unstructured {
	t.Helper()
	pooler := findManagedObj(ResolveManagedDatabase(managedDBPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Database.PgBouncer = pb
	})), cnpgKindPooler)
	require.NotNil(t, pooler, "the managed pooler must be rendered")
	return pooler
}

func TestPoolerPlacementUnset(t *testing.T) {
	pooler := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{Managed: true, Instances: 3})
	_, hasTemplate, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "template")
	_, hasStrategy, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "deploymentStrategy")
	assert.False(t, hasTemplate, "no placement set renders no pod template")
	assert.False(t, hasStrategy, "no strategy set renders no deployment strategy")
}

func TestPoolerAffinity(t *testing.T) {
	pooler := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{Managed: true, Instances: 3, Affinity: poolerOnePerNodeAffinity()})

	want, err := toUnstructured(poolerOnePerNodeAffinity())
	require.NoError(t, err)
	got, found, err := unstructured.NestedMap(pooler.Object, "spec", "template", "spec", "affinity")
	require.NoError(t, err)
	require.True(t, found, "the affinity is rendered into the Pooler's pod template")
	assert.Equal(t, want, got)

	containers, found, err := unstructured.NestedSlice(pooler.Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	assert.True(t, found, "the Pooler CRD requires containers in its pod template")
	assert.Equal(t, []interface{}{}, containers, "an empty list, not null: CloudNativePG supplies the pgbouncer container")
}

func TestPoolerDeploymentStrategy(t *testing.T) {
	pooler := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{Managed: true, Instances: 3, Strategy: poolerNoSurgeStrategy()})

	typ, _, _ := unstructured.NestedString(pooler.Object, "spec", "deploymentStrategy", "type")
	assert.Equal(t, "RollingUpdate", typ)
	surge, _, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "deploymentStrategy", "rollingUpdate", "maxSurge")
	unavailable, _, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "deploymentStrategy", "rollingUpdate", "maxUnavailable")
	assert.EqualValues(t, 0, surge)
	assert.EqualValues(t, 1, unavailable, "maxSurge 0 without maxUnavailable renders maxUnavailable 1")
}

func TestPoolerAffinityAndStrategyTogether(t *testing.T) {
	pooler := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{
		Managed: true, Instances: 3, Affinity: poolerOnePerNodeAffinity(), Strategy: poolerNoSurgeStrategy(),
	})
	_, hasAffinity, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "template", "spec", "affinity")
	_, hasStrategy, _ := unstructured.NestedFieldNoCopy(pooler.Object, "spec", "deploymentStrategy")
	assert.True(t, hasAffinity)
	assert.True(t, hasStrategy)
	assert.NoError(t, ManagedDatabaseRenderError(pooler))
}

func TestPoolerPlacementPartial(t *testing.T) {
	onlyAffinity := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{Managed: true, Affinity: poolerOnePerNodeAffinity()})
	_, hasStrategy, _ := unstructured.NestedFieldNoCopy(onlyAffinity.Object, "spec", "deploymentStrategy")
	assert.False(t, hasStrategy, "affinity alone renders no deployment strategy")

	onlyStrategy := renderPooler(t, &otilmv1alpha1.PgBouncerSpec{Managed: true, Strategy: poolerNoSurgeStrategy()})
	_, hasTemplate, _ := unstructured.NestedFieldNoCopy(onlyStrategy.Object, "spec", "template")
	assert.False(t, hasTemplate, "a strategy alone renders no pod template")
}

func TestPoolerPlacementIgnoredWhenNotManaged(t *testing.T) {
	objs := ResolveManagedDatabase(managedDBPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{
			Managed: false, Affinity: poolerOnePerNodeAffinity(), Strategy: poolerNoSurgeStrategy(),
		}
	}))
	assert.Nil(t, findManagedObj(objs, cnpgKindPooler), "placement does not bring back an opted-out pooler")
}
