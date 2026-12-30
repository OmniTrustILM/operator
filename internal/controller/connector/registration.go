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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/OmniTrustILM/operator/internal/monitoring"
	"github.com/OmniTrustILM/operator/internal/registration"
)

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
func (r *Reconciler) handleRegistration(ctx context.Context, conn *otilmv1alpha1.Connector, previous *metav1.Condition) time.Duration {
	if conn.Status.Phase != otilmv1alpha1.ConnectorPhaseRunning || conn.Spec.Registration == nil {
		return 0
	}

	targets := registration.Targets(conn.Spec.Registration)
	prior := priorResults(conn.Status.Registration)
	results := make([]otilmv1alpha1.RegistrationVersionStatus, 0, len(targets))
	var failures []string
	retry := false
	for _, target := range targets {
		result, found := findResult(prior, target.Version)
		if !found || !isSettled(result, conn.Generation) {
			var retryable bool
			result, retryable = r.registerVersion(ctx, conn, target)
			retry = retry || retryable
		}
		results = append(results, result)
		if result.Message != "" {
			failures = append(failures, failureText(result, len(targets)))
		}
	}
	conn.Status.Registration = registrationStatus(results, prior)

	if len(failures) == 0 {
		return 0
	}
	setRegistrationFailed(conn, previous, "Registration failed: "+strings.Join(failures, "; "))
	if !retry {
		return 0
	}
	return registrationRetry(conn)
}

// registrationRetry is the registration backoff, cut short when a health check is due earlier.
func registrationRetry(conn *otilmv1alpha1.Connector) time.Duration {
	backoff := registrationBackoff(conn)
	if healthCheck := connbuilder.ResolveHealthCheck(conn); healthCheck.Enabled {
		return min(backoff, healthCheck.Period)
	}
	return backoff
}

// priorResults lists the recorded result of each version. A status without versions was written by
// an operator that registered v2 only and did not record the name.
func priorResults(status *otilmv1alpha1.RegistrationStatus) []otilmv1alpha1.RegistrationVersionStatus {
	switch {
	case status == nil:
		return nil
	case len(status.Versions) == 0 && status.UUID != "":
		return []otilmv1alpha1.RegistrationVersionStatus{{
			Version:      otilmv1alpha1.ConnectorVersionV2,
			UUID:         status.UUID,
			Status:       status.Status,
			RegisteredAt: status.RegisteredAt,
		}}
	default:
		return status.Versions
	}
}

func findResult(results []otilmv1alpha1.RegistrationVersionStatus, version otilmv1alpha1.ConnectorVersion) (otilmv1alpha1.RegistrationVersionStatus, bool) {
	i := slices.IndexFunc(results, func(s otilmv1alpha1.RegistrationVersionStatus) bool { return s.Version == version })
	if i < 0 {
		return otilmv1alpha1.RegistrationVersionStatus{}, false
	}
	return results[i], true
}

// isSettled reports a version that must not be sent again: it is registered, or the platform
// rejected it for this generation.
func isSettled(result otilmv1alpha1.RegistrationVersionStatus, generation int64) bool {
	return result.UUID != "" ||
		(result.Status == otilmv1alpha1.RegistrationStatusFailed && result.ObservedGeneration == generation)
}

// registerVersion sends one registration. retryable reports a failure a later attempt can change.
func (r *Reconciler) registerVersion(ctx context.Context, conn *otilmv1alpha1.Connector, target registration.Target) (result otilmv1alpha1.RegistrationVersionStatus, retryable bool) {
	logger := log.FromContext(ctx).WithValues("version", target.Version)
	spec := conn.Spec.Registration
	result = otilmv1alpha1.RegistrationVersionStatus{
		Version:            target.Version,
		Name:               target.Name,
		ObservedGeneration: conn.Generation,
	}

	request := registration.BuildRequest(connbuilder.ServiceEndpoint(conn), spec, target)
	response, err := registration.Register(ctx, registration.NewClient(spec.PlatformURL), request)
	if err == nil {
		now := metav1.Now()
		result.UUID = response.UUID
		result.Status = otilmv1alpha1.RegistrationStatusValue(response.Status)
		result.RegisteredAt = &now
		r.Recorder.Eventf(conn, corev1.EventTypeNormal, monitoring.ReasonRegistered,
			"Connector version %s registered with platform, UUID: %s", target.Version, response.UUID)
		logger.Info("connector registered with platform", "uuid", response.UUID)
		return result, false
	}

	result.Message = err.Error()
	var platformErr *registration.Error
	switch {
	case !errors.As(err, &platformErr):
		logger.Error(err, "registration failed with unexpected error")
	case platformErr.Retryable:
		result.Message, retryable = platformErr.Message, true
		logger.Info("registration failed (retryable), will retry", "error", err)
	default:
		result.Message, result.Status = platformErr.Message, otilmv1alpha1.RegistrationStatusFailed
		logger.Info("registration failed (non-retryable), manual intervention needed", "error", err)
	}
	r.Recorder.Eventf(conn, corev1.EventTypeWarning, monitoring.ReasonRegistrationFailed,
		"Registration of version %s failed: %s", target.Version, result.Message)
	return result, retryable
}

// failureText names the version only when more than one is listed.
func failureText(result otilmv1alpha1.RegistrationVersionStatus, listed int) string {
	if listed < 2 {
		return result.Message
	}
	return string(result.Version) + ": " + result.Message
}

// registrationStatus puts the listed results first, then the registered versions no longer listed.
// The top-level fields show the first one.
func registrationStatus(listed, prior []otilmv1alpha1.RegistrationVersionStatus) *otilmv1alpha1.RegistrationStatus {
	versions := listed
	for _, p := range prior {
		if _, found := findResult(listed, p.Version); !found && p.UUID != "" {
			versions = append(versions, p)
		}
	}
	return &otilmv1alpha1.RegistrationStatus{
		UUID:         listed[0].UUID,
		Status:       listed[0].Status,
		RegisteredAt: listed[0].RegisteredAt,
		Versions:     versions,
	}
}

// setRegistrationFailed sets Degraded. A failure that was already there keeps its transition time:
// registrationBackoff grows with its age, and an unchanged failure leaves the status unchanged.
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

// registrationBackoff computes exponential backoff for registration retries.
// Uses the registration status to determine retry count via the Degraded condition's
// last transition time. Backoff: 5s, 10s, 20s, 40s, 80s, 160s, 300s (capped at 5m).
func registrationBackoff(conn *otilmv1alpha1.Connector) time.Duration {
	for _, c := range conn.Status.Conditions {
		if c.Type == condDegraded && c.Status == metav1.ConditionTrue && c.Reason == monitoring.ReasonRegistrationFailed {
			elapsed := time.Since(c.LastTransitionTime.Time)
			// Double the backoff based on how long we've been in degraded state
			backoff := registrationInitial
			for backoff < elapsed && backoff < registrationMax {
				backoff *= 2
			}
			if backoff > registrationMax {
				backoff = registrationMax
			}
			return backoff
		}
	}
	return registrationInitial
}
