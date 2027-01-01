/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

// gate_messaging_migration.go is the PHASE MACHINE of the messaging-migration engine: it
// carries out the decisions messaging_migration_trigger.go makes, persists where the
// migration has got to, and resumes there after a restart. The trigger layer decides; this
// file executes and remembers.
//
// PLACEMENT. The gate runs immediately after version resolution and BEFORE
// gateManagedDependencies, so nothing belonging to the target version — no topology object, no
// workload image — is applied until the engine allows it.
//
// THE RE-PIN. resolvePlatformVersion has already mutated the in-memory spec.version to the
// TARGET, and every builder resolves its bundle off that field. While the migration is still
// on the source virtual host (Fencing and Draining) the gate therefore re-pins that
// already-mutated copy BACK to the migration's source version and hands the rest of the
// reconcile the source bundle. Without it the very next apply would render the target
// topology beside a source vhost that has not drained — exactly what the migration exists to
// sequence. The pin is in-memory only, as resolvePlatformVersion's is: no spec is ever
// persisted. It also has to SURVIVE this file's own status writes, which is why every one of
// them goes through Reconciler.writeStatus rather than the client directly — see the reasoning
// there.
//
// THE CADENCE. Every phase that WAITS re-checks on migrationRequeueAfter. The gate must
// supply that requeue itself: it runs ahead of the messaging gate, so on a pass it
// short-circuits no later gate's requeue is reached, and on a pass it lets through the
// migration's own cadence is the only one that reflects how fast the engine needs to look
// again.
//
// SECURITY: every condition message and Event produced here carries version strings, phase
// names, workload names and spec field paths ONLY — never a virtual host, a hostname, a
// broker coordinate or a credential.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	platformbuilder "github.com/OmniTrustILM/operator/internal/builder/platform"
	"github.com/OmniTrustILM/operator/pkg/bom"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// migrationRequeueAfter is how long the reconciler waits before looking at an in-flight
// messaging migration again. Every WAITING phase returns it, so the engine's own progress —
// producers winding down, the source virtual host emptying — is re-checked on a cadence the
// migration owns rather than on whatever another gate happened to ask for.
const migrationRequeueAfter = 15 * time.Second

// defaultMigrationDrainTimeout bounds a reversible migration phase when the platform pins no
// spec.messaging.managed.drainTimeout. The CRD defaults that field, so this fallback matters
// only for a Platform built in memory (a unit test, or an object created before the field
// existed) — it mirrors the CRD default rather than inventing a second policy.
const defaultMigrationDrainTimeout = 15 * time.Minute

// migrationCRDOutdatedRequeue paces the retry of a conversion refused for an outdated Platform CRD:
// updating a CRD re-enqueues no Platform.
const migrationCRDOutdatedRequeue = 2 * time.Minute

// conditionMessagingMigration reports an in-flight messaging migration. True means one is
// running and progressing, with the phase as the reason; False means it has stopped — finished,
// aborted by the user, refused by the trigger layer, or held at a deadline it did not meet.
//
// Like MessagingReady / DatabaseReady it is an ADJUNCT: a migration that stops does not by
// itself make the platform Degraded, because the platform goes on running its source version
// at full strength. The refusals are the exception — those come from a spec the operator
// cannot act on, so they degrade.
const conditionMessagingMigration = "MessagingMigration"

// Condition reasons the phase machine produces (the phase names double as the progressing
// reasons, so the vocabulary is not duplicated). They are identity-free labels.
const (
	// reasonMigrationAborted: the user reverted spec.version while the migration was still
	// reversible, so the fence was lifted and the recorded state discarded.
	reasonMigrationAborted = "MigrationAborted"
	// reasonMigrationDrainTimeout: a reversible phase outlived
	// spec.messaging.managed.drainTimeout. The fence is lifted and the platform holds on its
	// source version; the migration record survives so it cannot silently restart.
	reasonMigrationDrainTimeout = "DrainTimeout"
	// reasonMigrationStateError: the migration state could not be written, or names a version
	// this operator build does not carry. The reconcile stops rather than act blindly.
	reasonMigrationStateError = "MigrationStateError"
	// reasonMigrationWorkloadKindChanged: a component's workloadType was changed while a
	// messaging migration is recorded — either a FENCED component whose recorded kind no longer
	// matches its render (migrationWorkloadKindFlip), or any component (core included, which is
	// never fenced) whose live workload kind no longer matches its render
	// (guardMigrationWorkloadKind). Refused in both cases.
	reasonMigrationWorkloadKindChanged = "MigrationWorkloadKindChanged"
	// reasonMigrationWorkloadKindPending: a component's workloadType switch is still
	// outstanding, so a messaging migration must not START on top of it — see
	// guardMigrationWorkloadKind.
	reasonMigrationWorkloadKindPending = "WorkloadKindSwitchPending"
	// reasonMigrationAbortWorkloadKind: a single edit reverted spec.version AND changed a
	// component's workloadType. The abort ran (the fence is lifted, the record discarded); the
	// SWITCH is what this pass refused — see guardMigrationWorkloadKind's kindGuardAbort stage.
	reasonMigrationAbortWorkloadKind = "WorkloadKindSwitchAfterAbort"
	// reasonMigrationTimeQualityMonitorEnabled: a messaging migration was requested while the
	// time-quality-monitor sidecar is enabled — see guardMigrationTimeQualityMonitor.
	reasonMigrationTimeQualityMonitorEnabled = "MigrationTimeQualityMonitorEnabled"
	// reasonMigrationInputsChanged: a migration-critical spec input changed mid-flight — see
	// migrationInputFingerprint for what that covers and why it cannot be followed.
	reasonMigrationInputsChanged = "MigrationInputsChanged"
	// reasonMigrationSourceVersionUnknown: the platform reports running a version this
	// operator build does not carry, so the engine cannot tell whether the requested move
	// renames the messaging topology. It refuses to render the target on that ignorance.
	reasonMigrationSourceVersionUnknown = "MigrationSourceVersionUnknown"
	// reasonMigrationPhaseUnknown: status.upgrade names a phase this build has no handler
	// for. Every phase authorises different work — one of them deletes the source topology —
	// so an unrecognised value stops the engine instead of falling through to any of them.
	reasonMigrationPhaseUnknown = "MigrationPhaseUnknown"
	// reasonMigrationCRDOutdated: the Platform CRD prunes the queue conversion's status.
	reasonMigrationCRDOutdated = "MigrationCRDOutdated"
)

// Event reasons for the migration's lifecycle transitions.
const (
	eventMigrationStarted = "MessagingMigrationStarted"
	eventMigrationPhase   = "MessagingMigrationPhase"
	eventMigrationAborted = "MessagingMigrationAborted"
	eventMigrationBlocked = "MessagingMigrationBlocked"
	// eventMigrationEdgeOpen: the platform runs without the API gateway, see migrationEdgeOpenNote.
	eventMigrationEdgeOpen = "MessagingMigrationEdgeOpen"
)

// migrationRender is what the migration gate leaves the rest of the reconcile to render and
// report: the version whose bundle every builder must resolve against, that bundle, and
// whether the engine needs another look soon.
//
// With no migration involved it is simply the version resolution's own answer. While a
// migration holds the platform on its source version it is the SOURCE bundle — which is also
// what finalizeReconcile records on status.observedVersion, so the pinned running version
// never claims a target the platform has not reached.
type migrationRender struct {
	// version is the platform version the reconcile renders and reports.
	version string
	// bundle is that version's bundle.
	bundle bom.Bundle
	// requeue asks for the migration cadence at the end of the pass.
	requeue bool
	// holdCore withholds Core's WORKLOAD from this pass's apply while everything else is
	// rendered normally. The staged cutover sets it until the topology and every workload Core's
	// init containers block on are in place — see migrationCuttingOverPhase. Core's
	// other children (its Service, ServiceAccount and ConfigMaps) are applied throughout; only
	// the pod template is held, so Core goes on serving the version it is already running.
	holdCore bool
}

// gateMessagingMigration decides and carries out this reconcile's messaging-migration work.
//
// It is called with the TARGET bundle and version the version resolution produced, and
// returns the bundle and version the rest of the reconcile must actually use — the same ones
// when no migration is in the way, the SOURCE ones while a migration holds the platform back.
// handled=true means the gate short-circuited the reconcile (a refusal, a failure, or a phase
// that must not render at all).
func (r *Reconciler) gateMessagingMigration(ctx context.Context, p *otilmv1alpha1.Platform, target bom.Bundle, targetVersion string) (migrationRender, bool, ctrl.Result, error) {
	render := migrationRender{version: targetVersion, bundle: target}

	source, handled, res, err := r.guardMigrationSourceKnown(ctx, p, target, targetVersion)
	if handled || err != nil {
		return render, true, res, err
	}

	live, err := r.liveQueueTypes(ctx, p, target)
	if err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
		return render, true, res, aerr
	}

	switch decision := decideMigration(p, source, target, live); decision.Action {
	case migrationActionNone:
		return render, false, ctrl.Result{}, nil

	case migrationActionVerifyPin:
		// The move looks additive only because spec.messaging.virtualHost pins a vhost that
		// resolves the same under both bundles. Confirm from the cluster that the platform is
		// actually ON that vhost before treating the move as needing no migration.
		if handled, res, err := r.guardMigrationVirtualHostPin(ctx, p, targetVersion); handled || err != nil {
			return render, true, res, err
		}
		return r.convertOnPinnedVirtualHost(ctx, p, source, target, targetVersion, live, render)

	case migrationActionRefuse:
		res, err := r.refuseMigration(ctx, p, decision)
		return render, true, res, err

	case migrationActionAbort:
		// Capture the target BEFORE the abort discards status.upgrade — it is what the refusal
		// below names, and it is gone the moment concludeMigration lands.
		aborted := p.Status.Upgrade.ToVersion
		if err := r.abortMigration(ctx, p); err != nil {
			res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
			return render, true, res, aerr
		}
		// The abort ALWAYS proceeds: it is the user's revert, and it lifts the fence. What must
		// not ride along with it is a workloadType switch requested in the SAME edit — the
		// switch deletes a workload the fence has only just released, and a delete issued in the
		// same pass races the restore. So the abort completes and the SWITCH is refused for this
		// pass; with no migration recorded, the next reconcile orchestrates it stop-before-start.
		if handled, res, err := r.guardMigrationWorkloadKind(ctx, p, aborted, kindGuardAbort); handled || err != nil {
			return render, true, res, err
		}
		// The abort restored exactly the prior state, and spec.version already names the
		// version the platform is running: the reconcile proceeds down the ordinary path.
		return render, false, ctrl.Result{}, nil

	case migrationActionStart:
		return r.startMigrationAction(ctx, p, targetVersion, render, nil)

	case migrationActionConvert:
		return r.startMigrationAction(ctx, p, targetVersion, render, queuesToConvert(p, source, target, live))

	default: // migrationActionResume
		return r.advanceMigration(ctx, p, render)
	}
}

// convertOnPinnedVirtualHost handles a move whose vhost a verified pin keeps: the queues may still
// change type in it. Converting them across an exchange rename is refused.
func (r *Reconciler) convertOnPinnedVirtualHost(ctx context.Context, p *otilmv1alpha1.Platform, source, target bom.Bundle, targetVersion string, live liveQueueTypes, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	convert := queuesToConvert(p, source, target, live)
	if len(convert) == 0 {
		return render, false, ctrl.Result{}, nil
	}
	if messagingExchangesRenamed(source, target) {
		res, err := r.refuseMigration(ctx, p, conversionAcrossRenameRefusal(p, target, targetVersion))
		return render, true, res, err
	}
	return r.startMigrationAction(ctx, p, targetVersion, render, convert)
}

// guardMigrationSourceKnown runs the two guards that must pass before ANY migration decision can
// be made, in this ORDER — a reviewed invariant, kept exactly as it was before this helper was
// extracted:
//
//  1. an empty observed version is a fresh install ONLY once the cluster confirms there is no
//     live platform underneath it (guardMigrationUnrecordedRunningVersion) — checked first,
//     and only when no migration is already recorded, so an in-flight one is never re-litigated;
//  2. the reported running version must be one this build can reason about, UNLESS a migration
//     is already in flight — an in-flight one is decided entirely from status.upgrade, so a
//     running version this operator build no longer carries must not silence one already
//     recorded.
//
// It returns the SOURCE bundle decideMigration needs; handled=true means one of the two guards
// short-circuited the reconcile and the returned bundle is the zero value.
func (r *Reconciler) guardMigrationSourceKnown(ctx context.Context, p *otilmv1alpha1.Platform, target bom.Bundle, targetVersion string) (bom.Bundle, bool, ctrl.Result, error) {
	// An EMPTY observed version resolves to the operator's default bundle, which reads as a
	// fresh install — so before that inference is acted on, confirm from the cluster that there
	// is no live platform underneath it. See guardMigrationUnrecordedRunningVersion.
	if p.Status.ObservedVersion == "" && !migrationInFlight(p) {
		if handled, res, err := r.guardMigrationUnrecordedRunningVersion(ctx, p, target, targetVersion); handled || err != nil {
			return bom.Bundle{}, true, res, err
		}
	}

	// With no migration recorded, an unrecognised running version is a REFUSAL, not a
	// shrug. The trigger's whole question — does this move rename the messaging virtual
	// host? — is answered from the running version's bundle, and without it the engine
	// cannot tell an additive upgrade from one that would render the target topology beside
	// a source vhost still holding traffic. Rendering the target anyway is the unsafe half of
	// that guess, so the reconcile stops in a terminal, user-correctable state instead.
	// (An empty observed version is a fresh install: bom.BundleFor resolves it, and the
	// trigger sees nothing running to migrate FROM.)
	source, sourceKnown := bom.BundleFor(p.Status.ObservedVersion)
	if !sourceKnown && !migrationInFlight(p) {
		message := fmt.Sprintf(
			"the platform reports running version %q, which this operator build does not carry, so it cannot tell whether moving to %s "+
				"renames the messaging topology; run an operator build that carries %q, or correct status.observedVersion — supported versions: %s",
			p.Status.ObservedVersion, targetVersion, p.Status.ObservedVersion, strings.Join(bom.SupportedVersions(), ", "))
		setMigrationCondition(p, metav1.ConditionFalse, reasonMigrationSourceVersionUnknown, message)
		res, err := r.steadyState(ctx, p, reasonMigrationSourceVersionUnknown, message)
		return bom.Bundle{}, true, res, err
	}
	return source, false, ctrl.Result{}, nil
}

// startMigrationAction runs the migrationActionStart path: the two guards that must refuse
// BEFORE anything is recorded, in order, and then begins the migration and advances it.
//
// Nothing has to be unwound if either guard refuses, because nothing has been written yet — and,
// for the same reason, neither guard may read status.upgrade (it is nil here; they take the
// source version from status.observedVersion / targetVersion instead).
func (r *Reconciler) startMigrationAction(ctx context.Context, p *otilmv1alpha1.Platform, targetVersion string, render migrationRender, convert []string) (migrationRender, bool, ctrl.Result, error) {
	// beginMigration persists the migration and the fence then records kinds, which is exactly
	// the state an outstanding workloadType switch has not settled.
	if handled, res, err := r.guardMigrationWorkloadKind(ctx, p, targetVersion, kindGuardStart); handled || err != nil {
		return render, true, res, err
	}
	// The time-quality-monitor sidecar is an unfenced PRODUCER riding Core's pod (Core itself is
	// never fenced — see platformbuilder.MigrationFenceTargets), so fencing every OTHER producer
	// while it keeps running would leave it refilling the very queue the drain needs to reach
	// zero, and the migration would grind until spec.messaging.managed.drainTimeout aborted it —
	// every time, not occasionally.
	if handled, res, err := r.guardMigrationTimeQualityMonitor(ctx, p, targetVersion); handled || err != nil {
		return render, true, res, err
	}
	if handled, res, err := r.guardConversionStatusStored(ctx, p, targetVersion, convert); handled || err != nil {
		return render, true, res, err
	}
	if err := r.beginMigration(ctx, p, targetVersion, convert); err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
		return render, true, res, aerr
	}
	return r.advanceMigration(ctx, p, render)
}

// guardConversionStatusStored refuses to start a queue conversion the API server would not record:
// a Platform CRD older than this operator prunes status.upgrade.queueConversion, and without it
// the cutover would complete without converting a queue. A dry-run status write shows what the
// CRD keeps without recording, fencing or re-enqueueing anything.
func (r *Reconciler) guardConversionStatusStored(ctx context.Context, p *otilmv1alpha1.Platform, targetVersion string, convert []string) (bool, ctrl.Result, error) {
	if len(convert) == 0 {
		return false, ctrl.Result{}, nil
	}
	now := metav1.Now()
	probe := p.DeepCopy()
	probe.Status.Upgrade = &otilmv1alpha1.UpgradeStatus{
		FromVersion: p.Status.ObservedVersion, ToVersion: targetVersion, Phase: otilmv1alpha1.MigrationPhaseFencing,
		StartedAt: now, PhaseStartedAt: now, QueueConversion: &otilmv1alpha1.QueueConversionStatus{Queues: convert},
	}
	if err := r.Status().Update(ctx, probe, client.DryRunAll); err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError,
			safeErrorf(err, "checking that the Platform CRD stores the queue conversion failed (%s)", apiFailureReason(err)))
		return true, res, aerr
	}
	if queueConversionInFlight(probe) {
		return false, ctrl.Result{}, nil
	}
	message := fmt.Sprintf(
		"the messaging migration to platform version %s converts queues in place, but the Platform CRD on this cluster "+
			"does not store status.upgrade.queueConversion; update the Platform CRD to this operator's version",
		targetVersion)
	setMigrationCondition(p, metav1.ConditionFalse, reasonMigrationCRDOutdated, message)
	res, err := r.steadyStateRequeue(ctx, p, reasonMigrationCRDOutdated, message, migrationCRDOutdatedRequeue)
	return true, res, err
}

// advanceMigration runs the recorded phase of a live migration.
//
// The two spec guards run first, for EVERY phase. The input-drift guard protects the
// migration's IDENTITY — which broker, which virtual hosts, which topology objects are source
// and which target — and the workload-kind guard protects a fence that is already holding
// workloads down. Both outlive the phase that raised them, so neither belongs inside one.
func (r *Reconciler) advanceMigration(ctx context.Context, p *otilmv1alpha1.Platform, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	if handled, res, err := r.guardMigrationInputs(ctx, p); handled || err != nil {
		return render, true, res, err
	}

	// A force authorisation left over from an earlier attempt stops counting as left over the
	// moment the operator clears the field, which is what lets them re-arm it for this one.
	if err := r.refreshForceAuthorization(ctx, p); err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
		return render, true, res, aerr
	}

	if name, recorded, requested, flipped := migrationWorkloadKindFlip(p); flipped {
		message := fmt.Sprintf(
			"workload %q is rendered as a %s but the messaging migration to platform version %s holds it fenced as a %s; "+
				"a workload of the other kind would start outside the fence and publish while the platform drains — "+
				"restore its workloadType until the migration finishes, or revert spec.version to %s to abort it",
			name, requested, p.Status.Upgrade.ToVersion, recorded, p.Status.Upgrade.FromVersion)
		setMigrationCondition(p, metav1.ConditionFalse, reasonMigrationWorkloadKindChanged, message)
		res, err := r.steadyState(ctx, p, reasonMigrationWorkloadKindChanged, message)
		return render, true, res, err
	}

	// The flip check above catches only a FENCED component's recorded-vs-requested kind. This
	// catches the live cluster disagreeing with the render, which is the only signal a CORE
	// workloadType change produces — core is deliberately never fenced.
	if handled, res, err := r.guardMigrationWorkloadKind(ctx, p, p.Status.Upgrade.ToVersion, kindGuardInFlight); handled || err != nil {
		return render, true, res, err
	}

	switch p.Status.Upgrade.Phase {
	case otilmv1alpha1.MigrationPhaseFencing:
		return r.migrationFencingPhase(ctx, p, render)

	case otilmv1alpha1.MigrationPhaseDraining:
		// messaging_migration_drain.go: poll the source virtual host until it is empty.
		return r.migrationDrainingPhase(ctx, p, render)

	case otilmv1alpha1.MigrationPhaseCuttingOver:
		// messaging_migration_cutover.go: move the platform onto the target topology in
		// dependency order. It is the first phase that renders the TARGET, so the source
		// re-pin deliberately does not apply to it.
		return r.migrationCuttingOverPhase(ctx, p, render)

	case otilmv1alpha1.MigrationPhaseCleaningUp:
		// messaging_migration_cleanup.go: reclaim the topology the platform has moved off, one
		// class at a time and behind a final barrier, then finish the migration. Like the
		// cutover it renders the TARGET — the source re-pin ended two phases ago — and it is
		// past the point of no return, so the deadline it applies ends a WAIT rather than
		// unwinding anything.
		return r.migrationCleaningUpPhase(ctx, p, render)

	default:
		// AN UNRECOGNISED PHASE IS AN ERROR, never a default action. The phase decides what
		// this pass is allowed to do, and one of the phases DELETES the source topology — so a
		// value written by a newer build, or corrupted, must stop the engine rather than pick
		// the most destructive interpretation of it. Nothing is unwound: the fence stays where
		// it is, and a build that understands the phase resumes from exactly here.
		cause := fmt.Errorf(
			"the messaging migration to platform version %s is recorded at phase %q, which this operator build does not implement",
			p.Status.Upgrade.ToVersion, p.Status.Upgrade.Phase)
		setMigrationCondition(p, metav1.ConditionFalse, reasonMigrationPhaseUnknown, cause.Error())
		res, err := r.degraded(ctx, p, reasonMigrationPhaseUnknown, cause)
		return render, true, res, err
	}
}

// migrationFencingPhase stops the platform's message producers and, once they are actually
// down, hands over to the drain.
//
// fenceWorkloads is idempotent and re-enterable: it records the complete set before the first
// patch and never re-records afterwards, so this runs unchanged whether it is the first pass
// or the first pass after a crash.
func (r *Reconciler) migrationFencingPhase(ctx context.Context, p *otilmv1alpha1.Platform, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	if migrationPhaseDeadlineExceeded(p, time.Now()) {
		return r.migrationDeadlineExit(ctx, p, render)
	}

	if err := r.fenceWorkloads(ctx, p); err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationFenceError, err)
		return render, true, res, aerr
	}

	stopped, err := r.fencedProducersStopped(ctx, p)
	if err != nil {
		res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationFenceError, err)
		return render, true, res, aerr
	}
	if stopped {
		if terr := r.transitionMigrationPhase(ctx, p, otilmv1alpha1.MigrationPhaseDraining); terr != nil {
			res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, terr)
			return render, true, res, aerr
		}
	}

	return r.holdOnSourceVersion(ctx, p, render)
}

// holdOnSourceVersion re-pins the in-memory spec.version back to the migration's source
// version and lets the reconcile CONTINUE against the source bundle.
//
// Continuing is the point: while the migration waits, the platform is a fully functioning
// deployment of its source version and must keep converging as one — its children reconciled,
// its readiness measured, its fence re-asserted behind every apply. What it must NOT do is
// render anything belonging to the target, which is precisely what the re-pin prevents.
func (r *Reconciler) holdOnSourceVersion(ctx context.Context, p *otilmv1alpha1.Platform, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	src, err := migrationSourceRender(p)
	if err != nil {
		res, derr := r.degraded(ctx, p, reasonMigrationStateError, err)
		return render, true, res, derr
	}
	src.requeue = true
	return src, false, ctrl.Result{}, nil
}

// migrationSourceRender re-pins the ALREADY-MUTATED in-memory spec.version back to the
// version the migration is moving away from, and returns that version's bundle.
//
// resolvePlatformVersion pins the TARGET onto spec.version so the builders resolve the bundle
// the reconciler gated on; for the phases that still live on the source virtual host that pin
// is the wrong one, and undoing it here is the single point where the target stops being
// rendered. In-memory only, exactly like the pin it overrides.
func migrationSourceRender(p *otilmv1alpha1.Platform) (migrationRender, error) {
	bundle, err := migrationSourceBundle(p)
	if err != nil {
		return migrationRender{}, err
	}
	from := p.Status.Upgrade.FromVersion
	p.Spec.Version = from
	return migrationRender{version: from, bundle: bundle}, nil
}

// migrationSourceBundle returns the bundle of the version an in-flight migration is moving away
// from, and refuses one this operator build does not carry.
//
// It is shared by everything that has to address the SOURCE — the re-pin, the drain's poll, and
// the cleanup's render of the topology to reclaim — so a missing bundle is one error with one
// wording rather than a per-caller guess.
func migrationSourceBundle(p *otilmv1alpha1.Platform) (bom.Bundle, error) {
	var from string
	if p.Status.Upgrade != nil {
		from = p.Status.Upgrade.FromVersion
	}
	bundle, ok := bom.BundleFor(from)
	if from == "" || !ok {
		return bom.Bundle{}, fmt.Errorf(
			"the in-flight messaging migration is moving away from platform version %q, which this operator build does not carry", from)
	}
	return bundle, nil
}

// refuseMigration reports a move the trigger layer will not make. It is a DETERMINISTIC,
// user-correctable state — the requested version is one the engine cannot get to from here —
// so it degrades and stops, terminal until a spec edit re-enqueues the Platform.
func (r *Reconciler) refuseMigration(ctx context.Context, p *otilmv1alpha1.Platform, d migrationDecision) (ctrl.Result, error) {
	setMigrationCondition(p, metav1.ConditionFalse, d.Reason, d.Message)
	return r.steadyState(ctx, p, d.Reason, d.Message)
}

// guardMigrationTimeQualityMonitor refuses to START a messaging migration while the
// time-quality-monitor sidecar is enabled.
//
// WHY REFUSED RATHER THAN FENCED ALONGSIDE THE OTHERS. The sidecar rides Core's pod, and CORE
// IS DELIBERATELY NEVER A FENCE TARGET (see platformbuilder.MigrationFenceTargets) — it is the
// drain's CONSUMER, the very thing the fence must go on running so the queues it empties keep
// emptying. Whenever a bundle renders the monitor, it is itself an unfenced PRODUCER: it
// publishes into the time-quality.results queue, which the Draining phase needs to reach zero
// along with every other drainable queue on the source virtual host. An operator-shipped
// producer the fence cannot see and cannot stop would refill that queue for as long as the
// sidecar keeps running, so the migration would grind until spec.messaging.managed.drainTimeout
// aborted it.
//
// THE GUARD READS THE RAW SPEC FLAG (m.Enabled), NOT platformbuilder.TimeQualityMonitorEnabled's
// bundle-gated derivation — deliberately, and it must stay that way. On the flagship
// 2.18.0 → 2.19.0 path the SOURCE bundle carries no monitor component at all, so the sidecar is
// not actually publishing anything while that particular drain runs; but refusing on the flag
// rather than on "does it render right now" is what keeps this guard, and the fingerprint's
// PRESENCE-CONDITIONAL timeQualityMonitor term (migration_inputs.go), honest across every bundle
// pair, including ones where the source itself renders the monitor. The operator does not permit
// an enabled monitor across a messaging migration, full stop, because on any bundle that renders
// it the sidecar would publish into queues the drain requires empty.
//
// Refused BEFORE anything is recorded, the same as guardMigrationWorkloadKind's kindGuardStart:
// beginMigration has not run yet, so there is nothing to unwind, and the source version is read
// through migrationSourceVersion (status.observedVersion) rather than status.upgrade, which is
// nil here.
//
// A DETERMINISTIC, user-correctable steady state: disable spec.core.timeQualityMonitor for the
// migration window (it can be re-enabled once the move completes — the target topology carries
// the same monitor-user role), or leave it enabled and revert spec.version to stay on the
// running version instead. No broker coordinate is named — only spec field paths and version
// strings.
func (r *Reconciler) guardMigrationTimeQualityMonitor(ctx context.Context, p *otilmv1alpha1.Platform, version string) (bool, ctrl.Result, error) {
	if m := p.Spec.Core.TimeQualityMonitor; m == nil || !m.Enabled {
		return false, ctrl.Result{}, nil
	}
	from := migrationSourceVersion(p)
	message := fmt.Sprintf(
		"the messaging migration to platform version %s cannot start while spec.core.timeQualityMonitor is enabled: the "+
			"sidecar rides core's pod, which the migration fence never stops (core is the drain's consumer, not one of its "+
			"producers), and the operator does not permit an enabled monitor across a messaging migration because on any "+
			"bundle that renders it the sidecar would publish into queues the drain requires empty — disable "+
			"spec.core.timeQualityMonitor for the migration window, then request %s again (the sidecar can be "+
			"re-enabled once the move completes), or revert spec.version to %s to stay on the version this platform is "+
			"currently running",
		version, version, from)
	setMigrationCondition(p, metav1.ConditionFalse, reasonMigrationTimeQualityMonitorEnabled, message)
	res, err := r.steadyState(ctx, p, reasonMigrationTimeQualityMonitorEnabled, message)
	return true, res, err
}

// beginMigration records a new migration and persists it BEFORE anything is fenced.
//
// On a failed write the in-memory record is dropped again, so the reconcile that reports the
// failure cannot leave a phase behind that the cluster never agreed to.
func (r *Reconciler) beginMigration(ctx context.Context, p *otilmv1alpha1.Platform, toVersion string, convert []string) error {
	now := metav1.Now()
	p.Status.Upgrade = &otilmv1alpha1.UpgradeStatus{
		FromVersion:    p.Status.ObservedVersion,
		ToVersion:      toVersion,
		Phase:          otilmv1alpha1.MigrationPhaseFencing,
		StartedAt:      now,
		PhaseStartedAt: now,
		// A force authorisation the spec ALREADY carried for this target belongs to some
		// earlier attempt, so it is marked carried over and authorises nothing here until the
		// operator clears it and sets it again for this one.
		ForceCarriedOver: migrationForceCarriedOver(p, toVersion),
	}
	if len(convert) > 0 {
		p.Status.Upgrade.QueueConversion = &otilmv1alpha1.QueueConversionStatus{Queues: convert}
	}
	// The fence is recorded in the same write: an API gateway that the spec turns off renders only
	// while the record lists it.
	fenced, err := r.recordFenceTargets(ctx, p)
	if err != nil {
		p.Status.Upgrade = nil
		return err
	}
	p.Status.Upgrade.Fenced = fenced
	// The migration-critical inputs are pinned in the same write that records the migration,
	// so there is never a pass that could act on a spec the record did not agree to.
	if fingerprint, ok := migrationInputFingerprint(p); ok {
		p.Status.Upgrade.InputsHash = fingerprint
	}
	if err := r.writeMigrationState(ctx, p, metav1.ConditionTrue,
		string(otilmv1alpha1.MigrationPhaseFencing), migrationProgressMessage(p)); err != nil {
		p.Status.Upgrade = nil
		return err
	}
	r.eventf(p, corev1.EventTypeNormal, eventMigrationStarted,
		"messaging migration from platform version %s to %s started", p.Status.Upgrade.FromVersion, toVersion)
	if migrationLeavesEdgeOpen(p) {
		r.event(p, corev1.EventTypeWarning, eventMigrationEdgeOpen, migrationEdgeOpenNote)
	}
	return nil
}

// transitionMigrationPhase moves the migration to its next phase and persists that BEFORE the
// phase's own work begins. A failed write rolls the in-memory phase back, so nothing acts on
// a stage the cluster has not recorded.
func (r *Reconciler) transitionMigrationPhase(ctx context.Context, p *otilmv1alpha1.Platform, next otilmv1alpha1.MigrationPhase) error {
	u := p.Status.Upgrade
	previous, previousStart, previousPolls, previousNext := u.Phase, u.PhaseStartedAt, u.CleanDrainPolls, u.NextDrainPollAt

	u.Phase = next
	u.PhaseStartedAt = metav1.Now()
	// Each phase's deadline, its progress counter and the poll floor that paced it are the
	// previous phase's, not the new one's: a phase begins with a full budget, nothing counted
	// and nothing to wait for.
	u.CleanDrainPolls, u.NextDrainPollAt = 0, nil

	if err := r.writeMigrationState(ctx, p, metav1.ConditionTrue, string(next), migrationProgressMessage(p)); err != nil {
		u.Phase, u.PhaseStartedAt, u.CleanDrainPolls, u.NextDrainPollAt = previous, previousStart, previousPolls, previousNext
		return err
	}
	r.eventf(p, corev1.EventTypeNormal, eventMigrationPhase,
		"messaging migration to platform version %s entered phase %s (from %s)", u.ToVersion, next, previous)
	return nil
}

// abortMigration unwinds a migration the user reverted while it was still reversible. The
// platform keeps running the version it started from, so the version it reports is left exactly
// as it is.
func (r *Reconciler) abortMigration(ctx context.Context, p *otilmv1alpha1.Platform) error {
	u := p.Status.Upgrade
	message := fmt.Sprintf("the messaging migration to platform version %s was aborted at phase %s; the platform keeps running version %s",
		u.ToVersion, u.Phase, u.FromVersion)
	return r.concludeMigration(ctx, p, "", reasonMigrationAborted, message, eventMigrationAborted)
}

// concludeMigration ends a migration for good, whichever way it ended: the fence is lifted
// workload by workload (each restore persisted as it completes) and only then is the record
// discarded.
//
// That order is deliberate. While the record survives, a crash mid-conclusion resumes as another
// conclusion and finishes the job; discarding it first would leave workloads at zero replicas
// with nothing left to say they should come back up.
//
// observedVersion, when non-empty, is pinned in the SAME write that discards the record — see
// finishMigration for why those two cannot be allowed to land separately. An empty value leaves
// the reported version untouched, which is what an abort needs.
func (r *Reconciler) concludeMigration(ctx context.Context, p *otilmv1alpha1.Platform, observedVersion, reason, message, eventReason string) error {
	if err := r.liftMigrationFence(ctx, p); err != nil {
		return err
	}

	recorded, reported := p.Status.Upgrade, p.Status.ObservedVersion
	p.Status.Upgrade = nil
	if observedVersion != "" {
		p.Status.ObservedVersion = observedVersion
	}
	if err := r.writeMigrationState(ctx, p, metav1.ConditionFalse, reason, message); err != nil {
		p.Status.Upgrade, p.Status.ObservedVersion = recorded, reported
		return err
	}
	r.event(p, corev1.EventTypeNormal, eventReason, message)
	return nil
}

// migrationDeadlineExit takes whichever exit a reversible phase that has outlived its deadline is
// entitled to: the forced cutover when the platform authorises one for THIS target, and otherwise
// the blocked wait.
//
// Both reversible phases route through it so the two cannot drift apart. They must not: the
// blocked state's own message offers the forced cutover, and it is written by the same
// blockMigration whichever phase expired — a phase that produced that message and then ignored the
// value it asked for would leave the platform with one working exit where its status advertises
// two.
func (r *Reconciler) migrationDeadlineExit(ctx context.Context, p *otilmv1alpha1.Platform, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	if migrationForceCutoverAuthorized(p) {
		return r.forceMigrationCutover(ctx, p, render)
	}
	return r.blockMigration(ctx, p, render)
}

// blockMigration ends the WAIT — not the migration — when a reversible phase outlives its
// deadline. The fence is lifted so the platform runs its source version at full strength, and
// the reason is recorded.
//
// The migration RECORD deliberately survives. Clearing it would hand the platform straight
// back to the trigger, which would see the same unchanged spec, start the same migration and
// fence the same producers — a loop the user could not break. Keeping it recorded makes the
// exits explicit and the user's: revert spec.version (which aborts), or authorise the forced
// cutover. The platform is not Degraded here: it is serving its source version normally.
func (r *Reconciler) blockMigration(ctx context.Context, p *otilmv1alpha1.Platform, render migrationRender) (migrationRender, bool, ctrl.Result, error) {
	if !migrationBlockedFor(p, reasonMigrationDrainTimeout) {
		if err := r.liftMigrationFence(ctx, p); err != nil {
			res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationFenceError, err)
			return render, true, res, aerr
		}

		u := p.Status.Upgrade
		message := fmt.Sprintf(
			"the messaging migration to platform version %s did not complete phase %s within %s; the fence has been lifted and the platform "+
				"keeps running version %s — revert spec.version to %s to abort the migration, or set "+
				"spec.messaging.managed.forceCutoverForVersion to %q to proceed and discard whatever has not drained",
			u.ToVersion, u.Phase, migrationDrainTimeout(p), u.FromVersion, u.FromVersion, u.ToVersion)
		if migrationLeavesEdgeOpen(p) {
			message += "; " + migrationEdgeOpenNote
		}

		if err := r.writeMigrationState(ctx, p, metav1.ConditionFalse, reasonMigrationDrainTimeout, message); err != nil {
			res, aerr := r.applyOrDegrade(ctx, p, reasonMigrationStateError, err)
			return render, true, res, aerr
		}
		r.event(p, corev1.EventTypeWarning, eventMigrationBlocked, message)
	}

	// Still the source version — the platform lives there until the user chooses an exit —
	// but with no migration cadence: nothing will change until they do.
	src, err := migrationSourceRender(p)
	if err != nil {
		res, derr := r.degraded(ctx, p, reasonMigrationStateError, err)
		return render, true, res, derr
	}
	return src, false, ctrl.Result{}, nil
}

// liftMigrationFence restores every workload the fence is still holding down, at the count it
// carried before. Each restore persists itself, and an entry already gone is a no-op, so the
// whole operation may be re-entered freely after a crash.
func (r *Reconciler) liftMigrationFence(ctx context.Context, p *otilmv1alpha1.Platform) error {
	if p.Status.Upgrade == nil {
		return nil
	}
	// Iterate a COPY: restoreWorkload removes each entry from the list it is given.
	for _, w := range slices.Clone(p.Status.Upgrade.Fenced) {
		if err := r.restoreWorkload(ctx, p, w); err != nil {
			return err
		}
	}
	return nil
}

// writeMigrationState persists status.upgrade together with the migration condition, and is a
// DELIBERATE DEVIATION from this package's "measure the world, then write status once in
// finalizeReconcile" pattern.
//
// Everywhere else that ordering is right: status is a MEASUREMENT taken after the pass's side
// effects, and a crash before the write loses only a measurement the next reconcile re-takes.
// The migration's state is not a measurement — it is the only record of side effects the next
// reconcile cannot re-derive. Fence the producers, crash before finalizeReconcile, and the
// restarted operator reads a Platform with no migration recorded: it re-applies the bundle's
// replica counts, silently un-fences the producers, and the migration is gone with messages
// already flowing back onto the source virtual host.
//
// So every phase transition is persisted BEFORE the side effect it authorises, and a failed
// write ABORTS the reconcile rather than proceeding: an effect must never run against a state
// the cluster does not know about. The opposite order is safe — a persisted phase whose effect
// has not run yet is simply performed on the next pass, because every phase's effect is
// idempotent.
func (r *Reconciler) writeMigrationState(ctx context.Context, p *otilmv1alpha1.Platform, status metav1.ConditionStatus, reason, message string) error {
	setMigrationCondition(p, status, reason, message)
	return r.writeStatus(ctx, p)
}

// setMigrationCondition records the migration's state on the Platform's conditions, following
// the package's convention of stamping observedGeneration on every condition it sets.
func setMigrationCondition(p *otilmv1alpha1.Platform, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type: conditionMessagingMigration, Status: status, Reason: reason,
		Message: message, ObservedGeneration: p.Generation, // versions/phases/field paths only — never a coordinate
	})
}

// migrationBlockedFor reports whether the migration is ALREADY recorded as stopped for this
// reason, so re-entering a terminal path on every reconcile repeats neither the Event nor the
// status write.
func migrationBlockedFor(p *otilmv1alpha1.Platform, reason string) bool {
	c := meta.FindStatusCondition(p.Status.Conditions, conditionMessagingMigration)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == reason
}

// migrationPhaseMessage is the progressing condition's text: the two versions and the stage,
// and nothing else.
func migrationPhaseMessage(u *otilmv1alpha1.UpgradeStatus) string {
	return fmt.Sprintf("messaging migration from platform version %s to %s is in phase %s",
		u.FromVersion, u.ToVersion, u.Phase)
}

// migrationEdgeOpenNote tells the user what the fence cannot do without the API gateway.
const migrationEdgeOpenNote = "the platform runs without the API gateway, so the migration does not stop traffic from outside: " +
	"stop the routes to core and mcp-server at the edge until the migration reaches phase CleaningUp"

// migrationLeavesEdgeOpen reports whether outside traffic goes on reaching the platform during
// the migration: the fence closes the API gateway, and this platform runs without one.
func migrationLeavesEdgeOpen(p *otilmv1alpha1.Platform) bool {
	return !slices.ContainsFunc(platformbuilder.MigrationFenceTargets(p), func(t platformbuilder.FenceTarget) bool {
		return t.Name == gatewayWorkloadName
	})
}

// migrationProgressMessage is the phase message, with migrationEdgeOpenNote while messages from
// outside can still hold up the drain or miss the cutover.
func migrationProgressMessage(p *otilmv1alpha1.Platform) string {
	u := p.Status.Upgrade
	message := migrationPhaseMessage(u)
	if u.Phase != otilmv1alpha1.MigrationPhaseCleaningUp && migrationLeavesEdgeOpen(p) {
		message += "; " + migrationEdgeOpenNote
	}
	return message
}

// migrationDrainTimeout is how long one reversible phase may take, from the platform's own
// spec.messaging.managed.drainTimeout or the CRD's default when it pins none.
func migrationDrainTimeout(p *otilmv1alpha1.Platform) time.Duration {
	if m := p.Spec.Messaging.Managed; m != nil && m.DrainTimeout != nil && m.DrainTimeout.Duration > 0 {
		return m.DrainTimeout.Duration
	}
	return defaultMigrationDrainTimeout
}

// migrationPhaseDeadlineExceeded reports whether the CURRENT phase has outlived its budget,
// measured from the phase's own start rather than the migration's: a phase that took a long
// time to reach still gets its full window.
//
// It applies to the reversible phases only. Past the cutover there is no state to go back to,
// so a deadline could not do anything useful with the answer.
func migrationPhaseDeadlineExceeded(p *otilmv1alpha1.Platform, now time.Time) bool {
	u := p.Status.Upgrade
	if u == nil || u.PhaseStartedAt.IsZero() {
		return false
	}
	if u.Phase != otilmv1alpha1.MigrationPhaseFencing && u.Phase != otilmv1alpha1.MigrationPhaseDraining {
		return false
	}
	return now.Sub(u.PhaseStartedAt.Time) > migrationDrainTimeout(p)
}

// migrationWorkloadKindFlip reports a fenced component whose EFFECTIVE workload kind no longer
// matches the kind the fence recorded for it — i.e. spec.<component>.workloadType was changed
// while the migration holds that component at zero replicas.
//
// The fence addresses the kind it recorded, so it would go on holding an object the render no
// longer produces while the newly-rendered workload of the other kind came up at the
// apiserver's default of one replica: a producer publishing to the very virtual host the
// migration is draining, invisible to the fence. The engine refuses the flip rather than
// chasing it, so the fence's record and the cluster can never disagree about what is stopped.
func migrationWorkloadKindFlip(p *otilmv1alpha1.Platform) (name, recorded, requested string, flipped bool) {
	if p.Status.Upgrade == nil {
		return "", "", "", false
	}
	kinds := make(map[string]string, len(platformbuilder.MigrationFenceTargets(p)))
	for _, t := range platformbuilder.MigrationFenceTargets(p) {
		kinds[t.Name] = t.Kind
	}
	for _, w := range p.Status.Upgrade.Fenced {
		if k, targeted := kinds[w.Name]; targeted && k != w.Kind {
			return w.Name, w.Kind, k, true
		}
	}
	return "", "", "", false
}

// fencedProducersStopped reports whether every EXPECTED producer has actually wound down, read
// from each one's OBSERVED replica count rather than the zero the fence wrote.
//
// The distinction is the whole point of the Fencing phase: patching .spec.replicas to zero is
// instantaneous, but a producer keeps publishing until its last pod is gone. Advancing to the
// drain on the patch alone would start counting an "empty" queue while messages were still
// arriving.
//
// Every entry the fence recorded must clear, and there are exactly two ways to clear:
//
//   - the entry was recorded ABSENT and the workload is still absent — there is no producer,
//     and if the render creates one it is fenced on sight (the entry is in the list) and this
//     answer goes back to "not stopped" until it is observed at zero; or
//   - the workload exists and its controller reports ZERO pods.
//
// A workload the fence recorded as RUNNING and that has since VANISHED is deliberately NOT
// stopped. The operator's own render re-creates its children on every pass, so a missing
// producer is a workload about to come back — treating it as stopped would hand the drain a
// virtual host that is about to be published to again.
func (r *Reconciler) fencedProducersStopped(ctx context.Context, p *otilmv1alpha1.Platform) (bool, error) {
	if p.Status.Upgrade == nil {
		return false, nil
	}
	for _, w := range p.Status.Upgrade.Fenced {
		obj, err := workloadObject(w.Kind)
		if err != nil {
			return false, err
		}
		if err := r.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: p.Namespace}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				if w.Absent {
					continue // expected to be missing, and still is
				}
				return false, nil // it was running when the fence recorded it: wait for it back, at zero
			}
			return false, fmt.Errorf("reading %s %q to check the fence has taken effect: %w", w.Kind, w.Name, err)
		}
		if workloadObservedReplicas(obj) > 0 {
			return false, nil
		}
	}
	return true, nil
}

// workloadObservedReplicas reads .status.replicas off a Deployment or StatefulSet — the pods
// the workload controller currently has, which only reaches zero once the last one is gone.
func workloadObservedReplicas(obj client.Object) int32 {
	switch w := obj.(type) {
	case *appsv1.Deployment:
		return w.Status.Replicas
	case *appsv1.StatefulSet:
		return w.Status.Replicas
	}
	return 0
}
