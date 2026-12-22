/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/pkg/bom"
)

// Messaging modes used by the trigger fixtures.
const (
	modeManaged  = "managed"
	modeExternal = "external"
)

// pinnedTestVirtualHost is a user-pinned spec.messaging.virtualHost: a vhost override always
// wins over the bundle default, so it resolves identically under every bundle.
const pinnedTestVirtualHost = "ilm-messages"

// migrationPlatform builds the minimal Platform the trigger layer reads: the messaging mode
// (with the managed block present, which MessagingManaged requires), the RUNNING version
// (status.observedVersion) and the REQUESTED one (spec.version).
func migrationPlatform(mode, observed, requested string) *otilmv1alpha1.Platform {
	p := &otilmv1alpha1.Platform{}
	p.Spec.Messaging.Mode = mode
	if mode == modeManaged {
		p.Spec.Messaging.Managed = &otilmv1alpha1.ManagedMessagingSpec{}
	}
	p.Spec.Version = requested
	p.Status.ObservedVersion = observed
	return p
}

// migratingPlatform builds a managed platform RUNNING 2.18.0 with a migration to 2.19.0 in
// flight at the given phase, whose spec.version now asks for `requested`. A migration's
// fromVersion is always the running version, which is what the engine records when it starts.
func migratingPlatform(requested string, phase otilmv1alpha1.MigrationPhase) *otilmv1alpha1.Platform {
	p := migrationPlatform(modeManaged, platformVersion218, requested)
	p.Status.Upgrade = &otilmv1alpha1.UpgradeStatus{
		FromVersion: p.Status.ObservedVersion, ToVersion: platformVersion219, Phase: phase,
	}
	return p
}

// bundleFor resolves a bundle for a fixture version, failing the test if the operator build
// does not carry it.
func bundleFor(t *testing.T, version string) bom.Bundle {
	t.Helper()
	b, ok := bom.BundleFor(version)
	require.True(t, ok, "fixture version %s must resolve to a bundle", version)
	return b
}

// TestDecideMigration is the whole trigger + refusal matrix, one row per semantic case. The
// decision layer is pure, so every row is a plain function call: no client, no envtest.
//
// The TRIGGER is a change of the EFFECTIVE messaging vhost (the bundle default overridden by
// spec.messaging.virtualHost) between the running and the requested bundle. Equal effective
// vhosts mean the ordinary additive apply path, never a migration.
func TestDecideMigration(t *testing.T) {
	cases := []struct {
		name         string
		platform     *otilmv1alpha1.Platform
		from, to     string
		wantAction   migrationAction
		wantReason   string
		messageParts []string
		live         liveQueueTypes
	}{
		{
			name:       "managed: the effective vhost is unchanged across the version bump",
			platform:   migrationPlatform(modeManaged, platformVersion217, platformVersion218),
			from:       platformVersion217,
			to:         platformVersion218,
			wantAction: migrationActionNone,
		},
		{
			// A pin resolves to the same vhost under both bundles, so the trigger sees no
			// rename — but only the CLUSTER can say whether the platform was already on that
			// vhost or is being moved onto it by this very update, so the decision is deferred
			// rather than waved through. See Reconciler.guardMigrationVirtualHostPin.
			name: "managed: a user-pinned virtualHost across a bundle-default rename is verified, not assumed",
			platform: func() *otilmv1alpha1.Platform {
				p := migrationPlatform(modeManaged, platformVersion218, platformVersion219)
				p.Spec.Messaging.VirtualHost = pinnedTestVirtualHost
				return p
			}(),
			from:       platformVersion218,
			to:         platformVersion219,
			wantAction: migrationActionVerifyPin,
		},
		{
			// The same pin between two bundles that already share a default vhost suppresses
			// nothing, so there is nothing to verify: this is the ordinary additive path.
			name: "managed: a user-pinned virtualHost between bundles with the same default is simply no migration",
			platform: func() *otilmv1alpha1.Platform {
				p := migrationPlatform(modeManaged, platformVersion217, platformVersion218)
				p.Spec.Messaging.VirtualHost = pinnedTestVirtualHost
				return p
			}(),
			from:       platformVersion217,
			to:         platformVersion218,
			wantAction: migrationActionNone,
		},
		{
			name:       "managed: the bundle default vhost changes → start",
			platform:   migrationPlatform(modeManaged, platformVersion218, platformVersion219),
			from:       platformVersion218,
			to:         platformVersion219,
			wantAction: migrationActionStart,
		},
		{
			name:       "external: the topology is renamed and nothing acknowledges it",
			platform:   migrationPlatform(modeExternal, platformVersion218, platformVersion219),
			from:       platformVersion218,
			to:         platformVersion219,
			wantAction: migrationActionRefuse,
			wantReason: reasonExternalMessagingMigrationRequired,
			messageParts: []string{
				"spec.messaging.migrationAcknowledgedForVersion",
				platformVersion219,
			},
		},
		{
			name: "external: the acknowledgement names the target version",
			platform: func() *otilmv1alpha1.Platform {
				p := migrationPlatform(modeExternal, platformVersion218, platformVersion219)
				p.Spec.Messaging.MigrationAcknowledgedForVersion = platformVersion219
				return p
			}(),
			from:       platformVersion218,
			to:         platformVersion219,
			wantAction: migrationActionNone,
		},
		{
			name: "external: a stale acknowledgement from a past upgrade does not authorize this one",
			platform: func() *otilmv1alpha1.Platform {
				p := migrationPlatform(modeExternal, platformVersion218, platformVersion219)
				p.Spec.Messaging.MigrationAcknowledgedForVersion = platformVersion218
				return p
			}(),
			from:         platformVersion218,
			to:           platformVersion219,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonExternalMessagingMigrationRequired,
			messageParts: []string{"spec.messaging.migrationAcknowledgedForVersion"},
		},
		{
			name:       "external: a purely additive topology change needs no acknowledgement",
			platform:   migrationPlatform(modeExternal, platformVersion217, platformVersion218),
			from:       platformVersion217,
			to:         platformVersion218,
			wantAction: migrationActionNone,
		},
		{
			// 2.20.0 adds the discovery-work queue on the same vhost and exchanges.
			name:       "managed: 2.19.0 -> 2.20.0 adds a queue on the same vhost, so no migration",
			platform:   migrationPlatform(modeManaged, platformVersion219, platformVersion220),
			from:       platformVersion219,
			to:         platformVersion220,
			wantAction: migrationActionNone,
		},
		{
			name:       "external: 2.19.0 -> 2.20.0 renames no exchange, so no acknowledgement",
			platform:   migrationPlatform(modeExternal, platformVersion219, platformVersion220),
			from:       platformVersion219,
			to:         platformVersion220,
			wantAction: migrationActionNone,
		},
		{
			// Skipping 2.19.0 still moves the vhost, so the engine runs the same migration.
			name:       "managed: 2.18.0 -> 2.20.0 changes the bundle default vhost → start",
			platform:   migrationPlatform(modeManaged, platformVersion218, platformVersion220),
			from:       platformVersion218,
			to:         platformVersion220,
			wantAction: migrationActionStart,
		},
		{
			name:         "external: 2.18.0 -> 2.20.0 renames the exchanges and nothing acknowledges it",
			platform:     migrationPlatform(modeExternal, platformVersion218, platformVersion220),
			from:         platformVersion218,
			to:           platformVersion220,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonExternalMessagingMigrationRequired,
			messageParts: []string{"spec.messaging.migrationAcknowledgedForVersion", platformVersion220},
		},
		{
			name:         "managed: a 2.17.0 source must pass through the stepping stone",
			platform:     migrationPlatform(modeManaged, platformVersion217, platformVersion219),
			from:         platformVersion217,
			to:           platformVersion219,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonSteppingStoneRequired,
			messageParts: []string{platformVersion217, "upgrade to " + platformVersion218 + " first", platformVersion219},
		},
		{
			name:       "no version change at all",
			platform:   migrationPlatform(modeManaged, platformVersion219, platformVersion219),
			from:       platformVersion219,
			to:         platformVersion219,
			wantAction: migrationActionNone,
		},
		{
			name:       "fresh install: nothing is running yet, so nothing can be migrated",
			platform:   migrationPlatform(modeManaged, "", platformVersion219),
			from:       platformVersion219,
			to:         platformVersion219,
			wantAction: migrationActionNone,
		},
		{
			name:       "in flight: this exact target resumes at the recorded phase",
			platform:   migratingPlatform(platformVersion219, otilmv1alpha1.MigrationPhaseDraining),
			from:       platformVersion218,
			to:         platformVersion219,
			wantAction: migrationActionResume,
		},
		{
			name:       "in flight: reverting to the source version while fencing aborts",
			platform:   migratingPlatform(platformVersion218, otilmv1alpha1.MigrationPhaseFencing),
			from:       platformVersion218,
			to:         platformVersion218,
			wantAction: migrationActionAbort,
		},
		{
			name:       "in flight: reverting to the source version while draining aborts",
			platform:   migratingPlatform(platformVersion218, otilmv1alpha1.MigrationPhaseDraining),
			from:       platformVersion218,
			to:         platformVersion218,
			wantAction: migrationActionAbort,
		},
		{
			name:         "in flight: reverting once the cutover began is refused (forward only)",
			platform:     migratingPlatform(platformVersion218, otilmv1alpha1.MigrationPhaseCuttingOver),
			from:         platformVersion218,
			to:           platformVersion218,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonMigrationForwardOnly,
			messageParts: []string{platformVersion219, string(otilmv1alpha1.MigrationPhaseCuttingOver)},
		},
		{
			name:         "in flight: reverting during cleanup is refused (forward only)",
			platform:     migratingPlatform(platformVersion218, otilmv1alpha1.MigrationPhaseCleaningUp),
			from:         platformVersion218,
			to:           platformVersion218,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonMigrationForwardOnly,
			messageParts: []string{platformVersion219},
		},
		{
			name:         "in flight: a third version cannot be requested mid-migration",
			platform:     migratingPlatform(platformVersion217, otilmv1alpha1.MigrationPhaseDraining),
			from:         platformVersion218,
			to:           platformVersion217,
			wantAction:   migrationActionRefuse,
			wantReason:   reasonMigrationInProgress,
			messageParts: []string{platformVersion219, platformVersion218},
		},
		{
			name:       "in flight: clearing spec.version follows the pin, which is the source version",
			platform:   migratingPlatform("", otilmv1alpha1.MigrationPhaseFencing),
			from:       platformVersion218,
			to:         platformVersion218,
			wantAction: migrationActionAbort,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := decideMigration(c.platform, bundleFor(t, c.from), bundleFor(t, c.to), c.live)

			assert.Equal(t, c.wantAction, got.Action)
			assert.Equal(t, c.wantReason, got.Reason)

			if c.wantAction == migrationActionRefuse {
				assert.NotEmpty(t, got.Message, "a refusal must carry an actionable message")
			} else {
				assert.Empty(t, got.Message, "only a refusal carries a message")
			}
			for _, part := range c.messageParts {
				assert.Contains(t, got.Message, part)
			}
			assertNoBrokerCoordinates(t, got.Message)
		})
	}
}

// assertNoBrokerCoordinates enforces the security invariant on everything the trigger layer
// produces: these strings become conditions and Events, so they may carry version strings and
// spec field paths only — never a vhost name, a host, a URL, or a credential.
func assertNoBrokerCoordinates(t *testing.T, message string) {
	t.Helper()
	forbidden := []string{
		bom.LegacyUnscopedVirtualHost, // the 2.17.0/2.18.0 vhost name
		"/",                           // the 2.19.0 vhost name, and any URL path
		pinnedTestVirtualHost,
		"amqp",
		"password",
		"@",
		// The queue-name class: "time-quality." covers every queue the messaging topology
		// carries under that prefix (time-quality.config, time-quality.config-request,
		// time-quality.results) — a literal queue name is a broker coordinate exactly like a
		// vhost or a host, and naming one in a user-facing message is the same leak this helper
		// exists to catch.
		"time-quality.",
	}
	for _, f := range forbidden {
		assert.NotContains(t, strings.ToLower(message), f,
			"trigger messages must never leak a broker coordinate")
	}
}

// TestMigrationInFlight proves the in-flight predicate reads exactly status.upgrade: its
// presence is what makes a migration in flight, its absence what makes one startable.
func TestMigrationInFlight(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion218, platformVersion219)
	assert.False(t, migrationInFlight(p), "no status.upgrade means no migration is running")

	assert.True(t, migrationInFlight(migratingPlatform(platformVersion219, otilmv1alpha1.MigrationPhaseFencing)))
}

// TestMessagingExchangesRenamed distinguishes the two shapes of topology change an external
// broker's owner faces: a RENAME (the platform stops publishing to an exchange it used —
// 2.18.0's czertainly became 2.19.0's ilm), which needs manual work on a foreign broker, from
// a purely ADDITIVE change (2.17.0 → 2.18.0 only adds one), which does not.
func TestMessagingExchangesRenamed(t *testing.T) {
	b217, b218, b219 := bundleFor(t, platformVersion217), bundleFor(t, platformVersion218), bundleFor(t, platformVersion219)

	assert.True(t, messagingExchangesRenamed(b218, b219), "the 2.19.0 exchange rename must be detected")
	assert.False(t, messagingExchangesRenamed(b217, b218), "adding an exchange is not a rename")
	assert.False(t, messagingExchangesRenamed(b219, bundleFor(t, platformVersion220)), "adding a queue is not a rename")
	assert.False(t, messagingExchangesRenamed(b218, b218), "a bundle is never a rename of itself")
}

// classicLiveQueues is a live 2.20.0 topology: every queue the 2.21.0 bundle declares, untyped.
func classicLiveQueues(t *testing.T) liveQueueTypes {
	t.Helper()
	live := liveQueueTypes{}
	for _, q := range bundleFor(t, platformVersion221).Messaging.Queues {
		live[q.Name] = ""
	}
	return live
}

// quorumLiveQueues is a live, already converted 2.21.0 topology.
func quorumLiveQueues(t *testing.T) liveQueueTypes {
	t.Helper()
	live := classicLiveQueues(t)
	for name := range live {
		live[name] = bom.QueueTypeQuorum
	}
	return live
}

// TestQueueConversionTriggersOnTypeChange: 2.20.0 -> 2.21.0 keeps the vhost and every queue name but
// changes their type, which is a conversion, not a no-op and not a vhost migration.
func TestQueueConversionTriggersOnTypeChange(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion220, platformVersion221)
	from, to := bundleFor(t, platformVersion220), bundleFor(t, platformVersion221)

	assert.Equal(t, migrationActionConvert, decideMigration(p, from, to, classicLiveQueues(t)).Action)
	// With no live objects read the source bundle's declaration still answers.
	assert.Equal(t, migrationActionConvert, decideMigration(p, from, to, nil).Action)
	assert.Len(t, queuesToConvert(p, from, to, nil), 12)
}

// TestQueueConversionTriggersOnLiveTypeAtEqualVersion: a develop platform already reports 2.21.0
// while its live queues are still classic; no version moves, yet it must convert.
func TestQueueConversionTriggersOnLiveTypeAtEqualVersion(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion221, platformVersion221)
	b := bundleFor(t, platformVersion221)

	assert.Equal(t, migrationActionConvert, decideMigration(p, b, b, classicLiveQueues(t)).Action)

	partly := quorumLiveQueues(t)
	partly["core"] = ""
	assert.Equal(t, []string{"core"}, queuesToConvert(p, b, b, partly))
}

// TestQueueConversionNotNeededWhenLiveMatches: converted queues, a fresh install and an
// unconverted queue's absence never start a conversion.
func TestQueueConversionNotNeededWhenLiveMatches(t *testing.T) {
	b := bundleFor(t, platformVersion221)
	cases := map[string]struct {
		observed string
		live     liveQueueTypes
	}{
		"already quorum":             {platformVersion221, quorumLiveQueues(t)},
		"no live queues at 2.21.0":   {platformVersion221, nil},
		"fresh install":              {"", nil},
		"2.20.0 -> 2.20.0 unchanged": {platformVersion220, classicLiveQueues(t)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			requested := platformVersion221
			target := b
			if c.observed == platformVersion220 {
				requested, target = platformVersion220, bundleFor(t, platformVersion220)
			}
			p := migrationPlatform(modeManaged, c.observed, requested)
			from := target
			if c.observed != "" {
				from = bundleFor(t, c.observed)
			}
			assert.Equal(t, migrationActionNone, decideMigration(p, from, target, c.live).Action)
		})
	}
}

// TestQuorumToQuorumMoveNeedsNoMigration: 2.21.0 -> 2.22.0 keeps the vhost, every queue name and
// the quorum type, so a managed broker neither migrates nor converts.
func TestQuorumToQuorumMoveNeedsNoMigration(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion221, platformVersion222)
	from, to := bundleFor(t, platformVersion221), bundleFor(t, platformVersion222)

	assert.Equal(t, migrationActionNone, decideMigration(p, from, to, quorumLiveQueues(t)).Action)
	assert.Equal(t, migrationActionNone, decideMigration(p, from, to, nil).Action)
	assert.Empty(t, queuesToConvert(p, from, to, quorumLiveQueues(t)))
}

// TestVhostRenameTakesMigrationPath: a move that also renames the vhost is the ordinary migration;
// its target topology is created with the target type, so nothing converts in place.
func TestVhostRenameTakesMigrationPath(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion218, platformVersion221)
	from, to := bundleFor(t, platformVersion218), bundleFor(t, platformVersion221)

	assert.Equal(t, migrationActionStart, decideMigration(p, from, to, nil).Action)
	assert.Empty(t, queuesToConvert(p, from, to, nil))
}

// TestExternalBrokerTypeOnlyChangeNeedsNoAck: the operator owns no queue of an external broker, and
// 2.21.0 runs on classic queues, so a type-only move is neither refused nor acknowledged.
func TestExternalBrokerTypeOnlyChangeNeedsNoAck(t *testing.T) {
	p := migrationPlatform(modeExternal, platformVersion220, platformVersion221)
	from, to := bundleFor(t, platformVersion220), bundleFor(t, platformVersion221)

	got := decideMigration(p, from, to, classicLiveQueues(t))
	assert.Equal(t, migrationActionNone, got.Action)
	assert.Empty(t, got.Reason)
}

// TestServiceBusNeedsNoConversion: Azure Service Bus has no RabbitMQ queues to convert.
func TestServiceBusNeedsNoConversion(t *testing.T) {
	p := migrationPlatform(modeExternal, platformVersion220, platformVersion221)
	p.Spec.Messaging.BrokerType = "servicebus"
	from, to := bundleFor(t, platformVersion220), bundleFor(t, platformVersion221)

	assert.Equal(t, migrationActionNone, decideMigration(p, from, to, nil).Action)
}

// TestQueueConversionKeepsSteppingStone: a 2.17.0 platform still has to pass through 2.18.0.
func TestQueueConversionKeepsSteppingStone(t *testing.T) {
	p := migrationPlatform(modeManaged, platformVersion217, platformVersion221)
	got := decideMigration(p, bundleFor(t, platformVersion217), bundleFor(t, platformVersion221), nil)

	assert.Equal(t, migrationActionRefuse, got.Action)
	assert.Equal(t, reasonSteppingStoneRequired, got.Reason)
}
