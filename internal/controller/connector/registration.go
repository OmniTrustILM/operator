/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/OmniTrustILM/operator/internal/monitoring"
	"github.com/OmniTrustILM/operator/internal/registration"
)

// failurePrefix starts the message of the Degraded condition of a failed registration.
const failurePrefix = "Registration failed: "

// previousRegistrationFailure is the Degraded condition a failed registration left behind.
// setPhaseRunning overwrites Degraded, so the condition is read before it.
func previousRegistrationFailure(conn *otilmv1alpha1.Connector) *metav1.Condition {
	degraded := meta.FindStatusCondition(conn.Status.Conditions, condDegraded)
	if degraded == nil || degraded.Status != metav1.ConditionTrue || degraded.Reason != monitoring.ReasonRegistrationFailed {
		return nil
	}
	return degraded.DeepCopy()
}

// handleRegistration registers each listed version of a Running connector that still needs it, and
// records the results. It returns how long to wait before a retry, zero when none is due.
func (r *Reconciler) handleRegistration(ctx context.Context, conn *otilmv1alpha1.Connector, previous *metav1.Condition) (time.Duration, error) {
	if conn.Status.Phase != otilmv1alpha1.ConnectorPhaseRunning || conn.Spec.Registration == nil {
		return 0, nil
	}

	targets := registration.Targets(conn.Spec.Registration)
	results := priorResults(conn.Status.Registration, previous)
	var rollout time.Duration
	for _, target := range targets {
		if result, _ := findResult(results, target.Version); !isDue(result, conn.Generation, time.Now()) {
			continue
		}
		complete, err := r.rolloutComplete(ctx, conn)
		if err != nil {
			return 0, err
		}
		if !complete {
			rollout = requeueDelay
			break
		}
		unchanged, err := r.readRegistration(ctx, conn)
		if err != nil {
			return 0, err
		}
		if !unchanged {
			break
		}
		results = priorResults(conn.Status.Registration, previous)
		result, _ := findResult(results, target.Version)
		if !isDue(result, conn.Generation, time.Now()) {
			continue
		}
		results = replaceResult(results, r.registerVersion(ctx, conn, target, result))
		if err := r.saveRegistration(ctx, conn, registrationStatus(targets, results)); err != nil {
			log.FromContext(ctx).Error(err, "failed to save the registration result")
			break
		}
	}
	conn.Status.Registration = registrationStatus(targets, results)

	failures, retryAfter := pendingWork(targets, results)
	if len(failures) > 0 {
		setRegistrationFailed(conn, previous, failurePrefix+strings.Join(failures, "; "))
	}
	return max(retryAfter, rollout), nil
}

// pendingWork returns the failures of the targets and how long to wait for the earliest retry, zero
// when none is due.
func pendingWork(targets []registration.Target, results []otilmv1alpha1.RegistrationVersionStatus) ([]string, time.Duration) {
	var failures []string
	var retryAfter time.Duration
	for _, target := range targets {
		result, _ := findResult(results, target.Version)
		if result.Message != "" {
			failures = append(failures, failureText(result, len(targets)))
		}
		if result.NextAttemptAt != nil {
			retryAfter = earliest(retryAfter, max(time.Until(result.NextAttemptAt.Time), time.Second))
		}
	}
	return failures, retryAfter
}

// rolloutComplete reports that only pods of the current template run and all are available. The
// platform calls the connector when it registers it, and an old pod may not serve the version yet.
func (r *Reconciler) rolloutComplete(ctx context.Context, conn *otilmv1alpha1.Connector) (bool, error) {
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: conn.Namespace, Name: connbuilder.ChildResourceName(conn)}
	if err := r.APIReader.Get(ctx, key, &deploy); err != nil {
		return false, err
	}
	status, desired := deploy.Status, ptr.Deref(deploy.Spec.Replicas, 1)
	return desired > 0 && status.ObservedGeneration >= deploy.Generation &&
		status.UpdatedReplicas == desired && status.Replicas == desired && status.AvailableReplicas == desired, nil
}

// readRegistration takes over the registration status the apiserver holds. The cache can lag behind
// this operator's own last write, and a version sent twice is refused. It reports false, and takes
// over nothing, when the spec changed or the Connector was replaced since conn was read.
func (r *Reconciler) readRegistration(ctx context.Context, conn *otilmv1alpha1.Connector) (bool, error) {
	var live otilmv1alpha1.Connector
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(conn), &live); err != nil {
		return false, err
	}
	if live.UID != conn.UID || live.Generation != conn.Generation {
		return false, nil
	}
	conn.Status.Registration = live.Status.Registration
	conn.ResourceVersion = live.ResourceVersion
	return true, nil
}

// earliest is the shorter of two delays, where zero means none.
func earliest(a, b time.Duration) time.Duration {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

// saveRegistration stores the results of an attempt at once, on the live Connector. The final status
// write fails when the spec changed in the meantime, and a UUID lost there cannot be had again: the
// platform refuses a second registration. After such a change conn keeps its resourceVersion, so the
// final write still fails and the status is computed anew.
func (r *Reconciler) saveRegistration(ctx context.Context, conn *otilmv1alpha1.Connector, status *otilmv1alpha1.RegistrationStatus) error {
	return retry.OnError(retry.DefaultBackoff, isTransient, func() error {
		var live otilmv1alpha1.Connector
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(conn), &live); err != nil {
			return err
		}
		if live.UID != conn.UID {
			return apierrors.NewNotFound(otilmv1alpha1.GroupVersion.WithResource("connectors").GroupResource(), conn.Name)
		}
		patch := client.MergeFromWithOptions(live.DeepCopy(), client.MergeFromWithOptimisticLock{})
		live.Status.Registration = status
		if err := r.Status().Patch(ctx, &live, patch); err != nil {
			return err
		}
		if live.Generation == conn.Generation {
			conn.ResourceVersion = live.ResourceVersion
		}
		return nil
	})
}

// isTransient reports a failed write worth repeating: all but one for a Connector that is gone.
func isTransient(err error) bool { return !apierrors.IsNotFound(err) }

// priorResults lists the recorded result of each version. A status without versions was written by
// an operator that registered v2 only and did not record the name. Its rejection is described by
// the condition in previous.
func priorResults(status *otilmv1alpha1.RegistrationStatus, previous *metav1.Condition) []otilmv1alpha1.RegistrationVersionStatus {
	if status == nil {
		return nil
	}
	if len(status.Versions) > 0 {
		return status.Versions
	}
	result := otilmv1alpha1.RegistrationVersionStatus{
		Version:      otilmv1alpha1.ConnectorVersionV2,
		UUID:         status.UUID,
		Status:       status.Status,
		RegisteredAt: status.RegisteredAt,
	}
	switch {
	case status.UUID != "":
	case status.Status == otilmv1alpha1.RegistrationStatusFailed && previous != nil:
		result.ObservedGeneration = previous.ObservedGeneration
		result.Message = strings.TrimPrefix(previous.Message, failurePrefix)
	default:
		return nil
	}
	return []otilmv1alpha1.RegistrationVersionStatus{result}
}

func findResult(results []otilmv1alpha1.RegistrationVersionStatus, version otilmv1alpha1.ConnectorVersion) (otilmv1alpha1.RegistrationVersionStatus, bool) {
	i := slices.IndexFunc(results, func(s otilmv1alpha1.RegistrationVersionStatus) bool { return s.Version == version })
	if i < 0 {
		return otilmv1alpha1.RegistrationVersionStatus{}, false
	}
	return results[i], true
}

// replaceResult returns results with result in place of the one of the same version.
func replaceResult(results []otilmv1alpha1.RegistrationVersionStatus, result otilmv1alpha1.RegistrationVersionStatus) []otilmv1alpha1.RegistrationVersionStatus {
	others := slices.DeleteFunc(slices.Clone(results), func(s otilmv1alpha1.RegistrationVersionStatus) bool {
		return s.Version == result.Version
	})
	return append(others, result)
}

// isDue reports a version to send now: it is not registered, and for this generation the platform
// neither rejected it nor is a retry still to wait for.
func isDue(result otilmv1alpha1.RegistrationVersionStatus, generation int64, now time.Time) bool {
	switch {
	case result.UUID != "":
		return false
	case result.ObservedGeneration != generation:
		return true
	case result.Status == otilmv1alpha1.RegistrationStatusFailed:
		return false
	default:
		return result.NextAttemptAt == nil || !now.Before(result.NextAttemptAt.Time)
	}
}

// registerVersion sends one registration. prior is the version's last result.
func (r *Reconciler) registerVersion(ctx context.Context, conn *otilmv1alpha1.Connector, target registration.Target, prior otilmv1alpha1.RegistrationVersionStatus) otilmv1alpha1.RegistrationVersionStatus {
	logger := log.FromContext(ctx).WithValues("version", target.Version)
	spec := conn.Spec.Registration
	result := otilmv1alpha1.RegistrationVersionStatus{
		Version:            target.Version,
		Name:               target.Name,
		ObservedGeneration: conn.Generation,
	}

	request := registration.BuildRequest(connbuilder.ServiceEndpoint(conn), spec, target)
	response, err := registration.Register(ctx, registration.NewClient(spec.PlatformURL), request)
	if err == nil {
		now := metav1.Now()
		result.UUID = response.UUID
		result.PlatformURL = response.PlatformURL
		result.Status = otilmv1alpha1.RegistrationStatusValue(response.Status)
		result.RegisteredAt = &now
		r.Recorder.Eventf(conn, corev1.EventTypeNormal, monitoring.ReasonRegistered,
			"Connector version %s registered with platform, UUID: %s", target.Version, response.UUID)
		logger.Info("connector registered with platform", "uuid", response.UUID)
		return result
	}

	result.Message = err.Error()
	var platformErr *registration.Error
	if errors.As(err, &platformErr) {
		result.Message = platformErr.Message
	}
	if platformErr != nil && platformErr.Retryable {
		if prior.ObservedGeneration == conn.Generation {
			result.FailedAttempts = prior.FailedAttempts
		}
		result.FailedAttempts++
		next := metav1.NewTime(time.Now().Add(registrationBackoff(result.FailedAttempts)))
		result.NextAttemptAt = &next
		logger.Info("registration failed (retryable), will retry", "error", err, "nextAttemptAt", next)
	} else {
		result.Status = otilmv1alpha1.RegistrationStatusFailed
		logger.Info("registration failed (non-retryable), manual intervention needed", "error", err)
	}
	r.Recorder.Eventf(conn, corev1.EventTypeWarning, monitoring.ReasonRegistrationFailed,
		"Registration of version %s failed: %s", target.Version, result.Message)
	return result
}

// failureText names the version only when more than one is listed.
func failureText(result otilmv1alpha1.RegistrationVersionStatus, listed int) string {
	if listed < 2 {
		return result.Message
	}
	return string(result.Version) + ": " + result.Message
}

// registrationStatus puts the results of the listed versions first, then those of registered versions
// no longer listed. The top-level fields show the first listed version.
func registrationStatus(targets []registration.Target, results []otilmv1alpha1.RegistrationVersionStatus) *otilmv1alpha1.RegistrationStatus {
	var listed, removed []otilmv1alpha1.RegistrationVersionStatus
	for _, target := range targets {
		if result, found := findResult(results, target.Version); found {
			listed = append(listed, result)
		}
	}
	for _, result := range results {
		if _, found := findResult(listed, result.Version); !found && result.UUID != "" {
			removed = append(removed, result)
		}
	}
	first, _ := findResult(listed, targets[0].Version)
	return &otilmv1alpha1.RegistrationStatus{
		UUID:         first.UUID,
		Status:       first.Status,
		RegisteredAt: first.RegisteredAt,
		Versions:     append(listed, removed...),
	}
}

// setRegistrationFailed sets Degraded. A failure that was already there keeps its transition time,
// so an unchanged failure leaves the status unchanged.
func setRegistrationFailed(conn *otilmv1alpha1.Connector, previous *metav1.Condition, message string) {
	condition := metav1.Condition{
		Type:               condDegraded,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: conn.Generation,
		Reason:             monitoring.ReasonRegistrationFailed,
		Message:            message,
	}
	if previous != nil {
		condition.LastTransitionTime = previous.LastTransitionTime
	}
	meta.SetStatusCondition(&conn.Status.Conditions, condition)
}

// keepRegistrationFailure sets Degraded back to the failure that setPhaseRunning cleared. The previous
// condition is restored as it was, because an older status keeps the refused generation only there.
// Without one, a pod failure may have replaced it, and the recorded results still hold the failure.
func keepRegistrationFailure(conn *otilmv1alpha1.Connector, previous *metav1.Condition) {
	if conn.Spec.Registration == nil {
		return
	}
	if previous != nil {
		meta.SetStatusCondition(&conn.Status.Conditions, *previous)
		return
	}
	failures, _ := pendingWork(registration.Targets(conn.Spec.Registration), priorResults(conn.Status.Registration, nil))
	if len(failures) > 0 {
		setRegistrationFailed(conn, nil, failurePrefix+strings.Join(failures, "; "))
	}
}

// registrationBackoff is the delay after the given number of failed attempts: 5s, doubled each time
// up to 5m.
func registrationBackoff(failedAttempts int32) time.Duration {
	backoff := registrationInitial
	for i := int32(1); i < failedAttempts && backoff < registrationMax; i++ {
		backoff *= 2
	}
	return min(backoff, registrationMax)
}
