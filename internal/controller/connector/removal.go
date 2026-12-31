/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/monitoring"
	"github.com/OmniTrustILM/operator/internal/registration"
)

const (
	removalRetryDelay = 10 * time.Second

	// removalLimit is how long after its deletion a Connector waits for an unreachable platform.
	removalLimit = 2 * time.Minute

	// removalTokenSeconds is the shortest lifetime the apiserver grants.
	removalTokenSeconds = 600

	serviceAccountUserPrefix = "system:serviceaccount:"
)

// removeFromPlatform removes the registered versions of a deleted Connector from the platform when
// registration.removeOnDelete is set. It returns how long to wait before the next attempt, zero when
// the deletion can continue. Whatever cannot be removed is reported and does not hold the deletion.
func (r *Reconciler) removeFromPlatform(ctx context.Context, conn *otilmv1alpha1.Connector) (time.Duration, error) {
	versions, err := r.versionsToRemove(ctx, conn)
	if err != nil {
		return 0, err
	}

	mayRetry := time.Since(conn.DeletionTimestamp.Time) < removalLimit
	var wait time.Duration
	for _, version := range versions {
		failure := r.removeVersion(ctx, version)
		again := mayRetry && isRetryableRemoval(failure)
		r.reportRemoval(ctx, conn, version, failure, again)
		if again {
			wait = removalRetryDelay
		}
	}
	return wait, nil
}

// versionsToRemove lists the versions the platform gave a UUID, none unless removeOnDelete is set.
// Both come from the apiserver: the cache can lag behind a registration that has just been saved.
func (r *Reconciler) versionsToRemove(ctx context.Context, conn *otilmv1alpha1.Connector) ([]otilmv1alpha1.RegistrationVersionStatus, error) {
	if conn.Spec.Registration == nil {
		return nil, nil
	}
	var live otilmv1alpha1.Connector
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(conn), &live); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if live.UID != conn.UID || live.Spec.Registration == nil || !live.Spec.Registration.RemoveOnDelete {
		return nil, nil
	}
	var registered []otilmv1alpha1.RegistrationVersionStatus
	for _, result := range priorResults(live.Status.Registration, nil) {
		if result.UUID != "" {
			registered = append(registered, result)
		}
	}
	return registered, nil
}

// removeVersion asks the platform that issued the version's UUID to remove it.
//
// SECURITY: the platform comes from the status, never from the spec. Otherwise the author of a
// Connector could register it with a server of their own that answers with the UUID of another
// connector, and then point platformUrl at the platform that has it. A UUID an older operator stored
// without its platform is therefore not removed.
func (r *Reconciler) removeVersion(ctx context.Context, version otilmv1alpha1.RegistrationVersionStatus) error {
	if version.PlatformURL == "" {
		return &registration.Error{Message: "the status does not record the platform it was registered with"}
	}
	token, err := r.platformToken(ctx, version.PlatformURL)
	if err != nil {
		return err
	}
	return registration.Remove(ctx, version.PlatformURL, version.UUID, token)
}

// platformToken requests a token of the operator's own ServiceAccount that only a receiver named
// audience accepts, so neither the Kubernetes API nor another platform does.
func (r *Reconciler) platformToken(ctx context.Context, audience string) (string, error) {
	review := &authenticationv1.SelfSubjectReview{}
	if err := r.Create(ctx, review); err != nil {
		return "", fmt.Errorf("reading the operator's identity: %w", err)
	}
	username := review.Status.UserInfo.Username
	namespace, name, found := strings.Cut(strings.TrimPrefix(username, serviceAccountUserPrefix), ":")
	if !found || !strings.HasPrefix(username, serviceAccountUserPrefix) {
		return "", &registration.Error{Message: "the operator does not run under a ServiceAccount"}
	}
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
		Audiences:         []string{audience},
		ExpirationSeconds: ptr.To[int64](removalTokenSeconds),
	}}
	// At its highest level the Kubernetes client logs whole answers, here with the token.
	silent := log.IntoContext(ctx, logr.Discard())
	if err := r.SubResource("token").Create(silent, account, request); err != nil {
		return "", fmt.Errorf("requesting a token: %w", err)
	}
	return request.Status.Token, nil
}

// isRetryableRemoval reports a failure a later attempt can change. A failure of the token request
// that is not an answer of the apiserver is one of the connection.
func isRetryableRemoval(err error) bool {
	if err == nil || errors.Is(err, registration.ErrNotFound) {
		return false
	}
	var platformErr *registration.Error
	if errors.As(err, &platformErr) {
		return platformErr.Retryable
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		return code >= http.StatusInternalServerError || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout
	}
	return true
}

// reportRemoval logs the outcome for one version and emits its event. A version the platform does
// not know was removed before, so it only goes to the log.
func (r *Reconciler) reportRemoval(ctx context.Context, conn *otilmv1alpha1.Connector, version otilmv1alpha1.RegistrationVersionStatus, err error, again bool) {
	logger := log.FromContext(ctx).WithValues("version", version.Version, "uuid", version.UUID)
	switch {
	case err == nil:
		logger.Info("connector removed from platform")
		r.Recorder.Eventf(conn, corev1.EventTypeNormal, monitoring.ReasonRemoved,
			"Connector version %s removed from platform, UUID: %s", version.Version, version.UUID)
		return
	case errors.Is(err, registration.ErrNotFound):
		logger.Info("the platform has no such connector, nothing to remove")
		return
	}

	message := err.Error()
	var platformErr *registration.Error
	if errors.As(err, &platformErr) {
		message = platformErr.Message
	}
	outcome := "it stays in the platform"
	if again {
		outcome = "the operator tries again"
	}
	logger.Info("failed to remove the connector from platform", "reason", message, "retry", again)
	r.Recorder.Eventf(conn, corev1.EventTypeWarning, monitoring.ReasonRemovalFailed,
		"Connector version %s, UUID %s, was not removed from platform, %s: %s", version.Version, version.UUID, outcome, message)
}
