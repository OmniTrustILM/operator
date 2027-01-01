/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"context"
	"strings"
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	platformbuilder "github.com/OmniTrustILM/operator/internal/builder/platform"
	"github.com/OmniTrustILM/operator/pkg/bom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	// versionWithoutGateway is a platform version that runs without the API gateway.
	versionWithoutGateway = "2.22.0"
	// versionAfterGatewaySwitch stands for a later version whose messaging topology differs.
	versionAfterGatewaySwitch = "2.23.0"
)

// A version that needs the API gateway is refused while the spec turns the gateway off, except during a
// migration: reverting spec.version must reach the abort that lifts the fence.
func TestResolvePlatformVersionWithoutTheGateway(t *testing.T) {
	tests := []struct {
		name    string
		version string
		upgrade *otilmv1alpha1.UpgradeStatus
		refused bool
	}{
		{name: "a version that needs it", version: platformVersion219, refused: true},
		{name: "the default version", version: "", refused: !bom.GatewayOptional(bom.DefaultVersion)},
		{name: "a version that runs without it", version: versionWithoutGateway},
		{name: "a revert during a migration", version: platformVersion218, upgrade: &otilmv1alpha1.UpgradeStatus{
			FromVersion: platformVersion218, ToVersion: versionWithoutGateway, Phase: otilmv1alpha1.MigrationPhaseDraining,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := migrationGatePlatform()
			p.Status.ObservedVersion = ""
			p.Spec.Version = tt.version
			p.Spec.Gateway.Enabled = ptr(false)
			p.Status.Upgrade = tt.upgrade
			r, _ := migrationReconciler(t, p, interceptor.Funcs{})

			_, _, handled, _, err := r.resolvePlatformVersion(context.Background(), p)
			require.NoError(t, err)
			assert.Equal(t, tt.refused, handled)
			cond := meta.FindStatusCondition(p.Status.Conditions, conditionDegraded)
			if tt.refused {
				require.NotNil(t, cond)
				assert.Equal(t, reasonGatewayRequired, cond.Reason)
				assert.Contains(t, cond.Message, "set spec.version to 2.22.0 or later")
			} else {
				assert.Nil(t, cond)
			}
		})
	}
}

// Without the API gateway the fence cannot stop traffic from outside; the condition says so until the cutover is over.
func TestMigrationProgressMessageWithoutTheGateway(t *testing.T) {
	message := func(enabled bool, from string, phase otilmv1alpha1.MigrationPhase) string {
		p := migratingGatePlatform(phase)
		p.Status.Upgrade.FromVersion, p.Status.Upgrade.ToVersion = from, versionAfterGatewaySwitch
		p.Spec.Version = versionWithoutGateway
		p.Spec.Gateway.Enabled = ptr(enabled)
		return migrationProgressMessage(p)
	}
	for _, phase := range []otilmv1alpha1.MigrationPhase{
		otilmv1alpha1.MigrationPhaseFencing, otilmv1alpha1.MigrationPhaseDraining, otilmv1alpha1.MigrationPhaseCuttingOver,
	} {
		assert.Contains(t, message(false, versionWithoutGateway, phase), migrationEdgeOpenNote, "phase %s", phase)
		assert.NotContains(t, message(true, versionWithoutGateway, phase), migrationEdgeOpenNote, "phase %s", phase)
		assert.NotContains(t, message(false, platformVersion218, phase), migrationEdgeOpenNote,
			"phase %s: the platform still runs the gateway of the version it moves from", phase)
	}
	assert.NotContains(t, message(false, versionWithoutGateway, otilmv1alpha1.MigrationPhaseCleaningUp), migrationEdgeOpenNote)
}

// A migration of a platform without the API gateway fences the other producers and announces the open edge.
func TestBeginMigrationWithoutTheGateway(t *testing.T) {
	p := migrationGatePlatform()
	p.Spec.Version = versionWithoutGateway
	p.Status.ObservedVersion = versionWithoutGateway
	p.Spec.Gateway.Enabled = ptr(false)
	r, rec := migrationReconciler(t, p, interceptor.Funcs{}, producerWorkloads(1, 2)[1])

	require.NoError(t, r.beginMigration(context.Background(), p, versionAfterGatewaySwitch, nil))

	cond := migrationCondition(storedPlatform(t, r))
	require.NotNil(t, cond)
	assert.Contains(t, cond.Message, migrationEdgeOpenNote)
	assert.Contains(t, strings.Join(drainEvents(rec), " "), eventMigrationEdgeOpen)

	require.NoError(t, r.fenceWorkloads(context.Background(), p))
	assert.Zero(t, replicasOf(t, r, schedulerWorkloadName))
	assert.Equal(t, []otilmv1alpha1.FencedWorkload{{Name: schedulerWorkloadName, Kind: kindDeployment, Replicas: 2}},
		storedPlatform(t, r).Status.Upgrade.Fenced)
}

// The edit that starts a migration also turns off a gateway that still runs: it stays, fenced, until the cutover.
func TestBeginMigrationFencesAGatewayTurnedOffInTheSameEdit(t *testing.T) {
	p := migrationGatePlatform()
	p.UID = testPlatformUID
	p.Spec.Version = versionWithoutGateway
	p.Status.ObservedVersion = versionWithoutGateway
	p.Spec.Gateway.Enabled = ptr(false)
	workloads := producerWorkloads(3, 2)
	workloads[0].SetOwnerReferences([]metav1.OwnerReference{ownedByPlatform(p)})
	r, rec := migrationReconciler(t, p, interceptor.Funcs{}, workloads...)
	require.False(t, platformbuilder.GatewayRendered(p))

	require.NoError(t, r.beginMigration(context.Background(), p, versionWithoutGateway, []string{"core"}))

	stored := storedPlatform(t, r)
	assert.Equal(t, otilmv1alpha1.FencedWorkload{Name: gatewayWorkloadName, Kind: kindDeployment, Replicas: 3},
		stored.Status.Upgrade.Fenced[0])
	assert.True(t, platformbuilder.GatewayRendered(stored))
	assert.NotContains(t, migrationCondition(stored).Message, migrationEdgeOpenNote)
	assert.NotContains(t, strings.Join(drainEvents(rec), " "), eventMigrationEdgeOpen)

	require.NoError(t, r.fenceWorkloads(context.Background(), p))
	assert.Zero(t, replicasOf(t, r, gatewayWorkloadName))
}

// Turning the gateway on or off changes what the recorded fence covers, so a migration in flight refuses it.
func TestMigrationRefusesTheGatewaySwitch(t *testing.T) {
	for _, enabledAtStart := range []bool{true, false} {
		p := migratingGatePlatform(otilmv1alpha1.MigrationPhaseDraining)
		p.Spec.Gateway.Enabled = ptr(enabledAtStart)
		r, _ := migrationReconciler(t, p, interceptor.Funcs{})

		handled, _, err := r.guardMigrationInputs(context.Background(), p)
		require.NoError(t, err)
		assert.False(t, handled)

		p.Spec.Gateway.Enabled = ptr(!enabledAtStart)
		handled, _, err = r.guardMigrationInputs(context.Background(), p)
		require.NoError(t, err)
		assert.True(t, handled)
		assert.Contains(t, migrationCondition(p).Message, "spec.gateway.enabled")
	}
}

// The target version no longer renders the gateway, but the source still runs it as another kind than the spec asks.
func TestMigrationRefusesAGatewayKindSwitchWithTheGatewayOff(t *testing.T) {
	for _, from := range []string{platformVersion218, versionWithoutGateway} {
		t.Run(from, func(t *testing.T) { refusesAGatewayKindSwitch(t, from) })
	}
}

func refusesAGatewayKindSwitch(t *testing.T, from string) {
	t.Helper()
	p := migrationGatePlatform()
	p.UID = testPlatformUID
	p.Status.ObservedVersion = from
	p.Spec.Version = versionWithoutGateway
	p.Spec.Gateway.Enabled = ptr(false)
	p.Spec.Gateway.WorkloadType = otilmv1alpha1.WorkloadKindStatefulSet
	live := producerWorkloads(2, 1)[0]
	live.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: otilmv1alpha1.GroupVersion.String(), Kind: "Platform", Name: p.Name, UID: p.UID, Controller: ptr(true),
	}})
	r, _ := migrationReconciler(t, p, interceptor.Funcs{}, live)

	handled, _, err := r.guardMigrationWorkloadKind(context.Background(), p, versionWithoutGateway, kindGuardStart)
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, reasonMigrationWorkloadKindPending, migrationCondition(p).Reason)
	remedy := "revert spec.version to " + from
	if from == versionWithoutGateway {
		remedy = "restore that component's workloadType"
	}
	assert.Contains(t, migrationCondition(p).Message, remedy)
}

// The cutover to a version without the gateway drops it from the fence and leaves it at zero for the prune.
func TestCutoverDoesNotReopenAGatewayThatIsOff(t *testing.T) {
	p := cutoverPlatform(fencedGateway())
	p.Spec.Gateway.Enabled = ptr(false)
	r, _ := migrationReconciler(t, p, interceptor.Funcs{},
		cutoverWorkload(gatewayWorkloadName, gatewayImageOf(p), platformVersion219, 0, true))

	cleared, err := r.releaseFencedWorkload(context.Background(), p, gatewayWorkloadName)
	require.NoError(t, err)
	assert.True(t, cleared)
	assert.Empty(t, storedPlatform(t, r).Status.Upgrade.Fenced)
	assert.Zero(t, replicasOf(t, r, gatewayWorkloadName))
}

// A component only the target version renders is still compared.
func TestMigrationRefusesAKindSwitchOfATargetOnlyComponent(t *testing.T) {
	p := migrationGatePlatform()
	p.UID = testPlatformUID
	p.Status.ObservedVersion = "2.20.0"
	p.Spec.Version = "2.21.0"
	p.Spec.MCP.Enabled = true
	p.Spec.MCP.WorkloadType = otilmv1alpha1.WorkloadKindStatefulSet
	live := cutoverWorkload("mcp-server", "mcp-server", "2.21.0", 1, true)
	live.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: otilmv1alpha1.GroupVersion.String(), Kind: "Platform", Name: p.Name, UID: p.UID, Controller: ptr(true),
	}})
	r, _ := migrationReconciler(t, p, interceptor.Funcs{}, live)

	handled, _, err := r.guardMigrationWorkloadKind(context.Background(), p, "2.21.0", kindGuardInFlight)
	require.NoError(t, err)
	assert.True(t, handled)
}
