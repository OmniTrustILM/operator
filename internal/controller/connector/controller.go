/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

// Package connector implements the Kubernetes reconciler for Connector custom resources.
package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/OmniTrustILM/operator/internal/checksum"
	"github.com/OmniTrustILM/operator/internal/connectorhealth"
	"github.com/OmniTrustILM/operator/internal/monitoring"
	"github.com/OmniTrustILM/operator/pkg/capabilities"
)

// msgRefNotFound formats the missing-reference condition/event message
// (kind = "Secret"/"ConfigMap", name = the referenced object).
const msgRefNotFound = "%s %q not found"

const (
	finalizerName       = "otilm.com/finalizer"
	requeueDelay        = 30 * time.Second
	registrationInitial = 5 * time.Second
	registrationMax     = 5 * time.Minute
	condAvailable       = "Available"
	condProgressing     = "Progressing"
	condDegraded        = "Degraded"
	condHealthy         = "Healthy"
	reasonNotRunning    = "NotRunning"
	reasonScaledToZero  = "ScaledToZero"
)

// appliedAnnotation lists the annotation keys the operator wrote on an object, separated by commas.
const appliedAnnotation = "otilm.com/applied-annotations"

// maxConcurrentReconciles lets other Connectors reconcile while a health check waits out its timeout.
const maxConcurrentReconciles = 4

// serviceMonitorGK is the Prometheus operator's ServiceMonitor, served only where its CRD is installed.
var serviceMonitorGK = schema.GroupKind{Group: "monitoring.coreos.com", Kind: "ServiceMonitor"}

// Reconciler reconciles a Connector object.
type Reconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// APIReader reads past the cache what a registration depends on.
	APIReader client.Reader

	// HealthClient replaces connectorhealth.NewHTTPClient for the health checks when set.
	HealthClient *http.Client

	// OperatorNamespace is the namespace the operator runs in. Each connector's NetworkPolicy
	// admits the operator's pods from it, so the health check reaches the connector. Empty admits
	// no operator.
	OperatorNamespace string

	// CommonMetadata is added to every object of every connector; a connector's own
	// commonLabels and commonAnnotations win.
	CommonMetadata connbuilder.CommonMetadata
}

// The Connector reconciler creates Deployments/Services/ServiceAccounts via
// CreateOrUpdate with owner references (removed by owner-ref GC, never an explicit
// Delete), so those need no delete verb. It DOES issue an explicit Delete to prune a
// now-disabled PodDisruptionBudget / ServiceMonitor / NetworkPolicy, so those keep delete.
// +kubebuilder:rbac:groups=otilm.com,resources=connectors,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=otilm.com,resources=connectors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=otilm.com,resources=connectors/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//
// The right to create tokens covers the operator's own ServiceAccount only. A marker cannot express
// that, so config/rbac/token_request_role.yaml holds it.

// Reconcile implements the 10-step reconciliation loop for Connector resources.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	startTime := time.Now()

	defer func() {
		monitoring.ReconciliationDurationSeconds.WithLabelValues(req.Name, req.Namespace).Observe(time.Since(startTime).Seconds())
	}()

	// ---------- Step 1: Fetch Connector CR ----------
	conn, err := r.fetchConnector(ctx, req)
	if conn == nil {
		return ctrl.Result{}, err
	}

	// ---------- Step 2: Finalizer management ----------
	result, err := r.handleFinalizer(ctx, req, conn)
	if result != nil || err != nil {
		return ptr.Deref(result, ctrl.Result{}), err
	}

	// ---------- Step 3: Set phase Deploying / Progressing ----------
	previousFailure := previousRegistrationFailure(conn)
	previousPhase := r.setInitialPhase(conn)

	// ---------- Step 4: Check the existing ServiceAccount and compute checksums ----------
	requeueResult, err := r.checkExistingServiceAccount(ctx, conn)
	if requeueResult != nil {
		return *requeueResult, nil
	}
	if err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return ctrl.Result{}, err
	}
	combinedChecksum, requeueResult, err := r.computeChecksums(ctx, req, conn)
	if requeueResult != nil {
		return *requeueResult, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	// ---------- Step 5: Reconcile child resources ----------
	if err := r.reconcileChildResources(ctx, req, conn, combinedChecksum); err != nil {
		return ctrl.Result{}, err
	}

	// ---------- Step 6: Check Deployment status ----------
	currentDeploy, err := r.updateDeploymentStatus(ctx, req, conn)
	if err != nil {
		return ctrl.Result{}, err
	}
	conn.Status.ObservedGeneration = conn.Generation
	conn.Status.Replicas = currentDeploy.Status.Replicas
	conn.Status.ReadyReplicas = currentDeploy.Status.ReadyReplicas
	conn.Status.Endpoint = connbuilder.ServiceEndpoint(conn)
	conn.Status.CurrentImage, _ = common.ResolveImage(nil, "", otilmv1alpha1.ImageSpec{}, conn.Spec.Image)
	conn.Status.ConfigChecksum = combinedChecksum

	previousPhase, err = r.saveRunning(ctx, conn, previousPhase, previousFailure)
	if err != nil {
		logger.Error(err, "failed to save the Running phase")
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return ctrl.Result{}, err
	}
	r.reconcileHealthCondition(ctx, conn)

	// ---------- Step 7: Platform registration ----------
	retryAfter, err := r.handleRegistration(ctx, conn, previousFailure)
	if err != nil {
		logger.Error(err, "failed to read the registration status")
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return ctrl.Result{}, err
	}

	// ---------- Step 8: Update CR status ----------
	if err := r.Status().Update(ctx, conn); err != nil {
		logger.Error(err, "failed to update Connector status")
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return ctrl.Result{}, err
	}

	// ---------- Step 9: Emit events ----------
	r.emitPhaseTransitionEvents(conn, previousPhase)

	// ---------- Step 10: Determine requeue ----------
	if retryAfter > 0 {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "requeue").Inc()
		return ctrl.Result{RequeueAfter: earliest(retryAfter, healthCheckRequeue(conn).RequeueAfter)}, nil
	}
	monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "success").Inc()

	switch conn.Status.Phase {
	case otilmv1alpha1.ConnectorPhaseRunning:
		return healthCheckRequeue(conn), nil
	case otilmv1alpha1.ConnectorPhaseScaledDown:
		return ctrl.Result{}, nil
	default:
		return ctrl.Result{RequeueAfter: requeueDelay}, nil
	}
}

// fetchConnector retrieves the Connector CR. Returns nil conn if the resource is
// not found (deleted) or on error.
func (r *Reconciler) fetchConnector(ctx context.Context, req ctrl.Request) (*otilmv1alpha1.Connector, error) {
	logger := log.FromContext(ctx)
	var conn otilmv1alpha1.Connector
	if err := r.Get(ctx, req.NamespacedName, &conn); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("Connector resource not found, likely deleted")
			return nil, nil
		}
		logger.Error(err, "unable to fetch Connector")
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return nil, err
	}
	return &conn, nil
}

// handleFinalizer manages adding/removing the finalizer. Returns a result when the Connector is
// being deleted and no further reconciliation is needed.
func (r *Reconciler) handleFinalizer(ctx context.Context, req ctrl.Request, conn *otilmv1alpha1.Connector) (*ctrl.Result, error) {
	hasFinalizer := controllerutil.ContainsFinalizer(conn, finalizerName)
	switch {
	case conn.DeletionTimestamp != nil && hasFinalizer:
		return r.finishDeletion(ctx, conn)
	case conn.DeletionTimestamp != nil:
		return &ctrl.Result{}, nil
	case hasFinalizer:
		return nil, nil
	}

	controllerutil.AddFinalizer(conn, finalizerName)
	if err := r.Update(ctx, conn); err != nil {
		log.FromContext(ctx).Error(err, "failed to add finalizer")
		return nil, err
	}
	// Re-fetch after update to avoid conflicts.
	return nil, r.Get(ctx, req.NamespacedName, conn)
}

// finishDeletion does the operator's part of a deletion and removes the finalizer, unless the
// platform has to be asked again first.
func (r *Reconciler) finishDeletion(ctx context.Context, conn *otilmv1alpha1.Connector) (*ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if err := client.IgnoreNotFound(r.releaseExistingServiceAccount(ctx, conn)); err != nil {
		logger.Error(err, "failed to release the ServiceAccount")
		return nil, err
	}
	wait, err := r.removeFromPlatform(ctx, conn)
	if err != nil {
		logger.Error(err, "failed to read the registration status")
		return nil, err
	}
	if wait > 0 {
		return &ctrl.Result{RequeueAfter: wait}, nil
	}
	r.Recorder.Event(conn, corev1.EventTypeNormal, monitoring.ReasonDeleting, "Connector is being deleted")
	controllerutil.RemoveFinalizer(conn, finalizerName)
	if err := r.Update(ctx, conn); err != nil {
		logger.Error(err, "failed to remove finalizer")
		return nil, err
	}
	return &ctrl.Result{}, nil
}

// setInitialPhase sets the Deploying phase and Progressing condition when the
// Connector is first seen or its generation changes. Returns the previous phase.
func (r *Reconciler) setInitialPhase(conn *otilmv1alpha1.Connector) otilmv1alpha1.ConnectorPhase {
	previousPhase := conn.Status.Phase
	if conn.Status.Phase == "" || conn.Status.ObservedGeneration != conn.Generation {
		conn.Status.Phase = otilmv1alpha1.ConnectorPhaseDeploying
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               condProgressing,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: conn.Generation,
			Reason:             "Reconciling",
			Message:            "Connector resources are being reconciled",
		})
	}
	return previousPhase
}

// computeChecksums computes checksums for all referenced Secrets and ConfigMaps.
func (r *Reconciler) computeChecksums(ctx context.Context, req ctrl.Request, conn *otilmv1alpha1.Connector) (string, *ctrl.Result, error) {
	checksums := make(map[string]string)

	secretNames := make([]string, len(conn.Spec.SecretRefs))
	for i, sr := range conn.Spec.SecretRefs {
		secretNames[i] = sr.Name
	}
	secretResults, requeueResult, err := r.computeRefChecksums(ctx, conn, "Secret", secretNames, func(name string) (string, error) {
		var secret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: conn.Namespace}, &secret); err != nil {
			return "", err
		}
		return checksum.ComputeSecretChecksum(&secret), nil
	}, monitoring.ReasonMissingSecret)
	if requeueResult != nil {
		return "", requeueResult, nil
	}
	if err != nil {
		return "", nil, err
	}
	for _, sr := range secretResults {
		checksums[sr.key] = sr.checksum
	}

	cmNames := make([]string, len(conn.Spec.ConfigMapRefs))
	for i, cmr := range conn.Spec.ConfigMapRefs {
		cmNames[i] = cmr.Name
	}
	cmResults, requeueResult, err := r.computeRefChecksums(ctx, conn, "ConfigMap", cmNames, func(name string) (string, error) {
		var cm corev1.ConfigMap
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: conn.Namespace}, &cm); err != nil {
			return "", err
		}
		return checksum.ComputeConfigMapChecksum(&cm), nil
	}, monitoring.ReasonMissingConfigMap)
	if requeueResult != nil {
		return "", requeueResult, nil
	}
	if err != nil {
		return "", nil, err
	}
	for _, cr := range cmResults {
		checksums[cr.key] = cr.checksum
	}

	_ = req // used by caller for metrics labels
	return checksum.CombineChecksums(checksums), nil, nil
}

// checkExistingServiceAccount reports a missing ServiceAccount of a Connector that uses an existing
// one. It runs before the other references are checked, so that a missing Secret does not delay the
// release of the ServiceAccount.
func (r *Reconciler) checkExistingServiceAccount(ctx context.Context, conn *otilmv1alpha1.Connector) (*ctrl.Result, error) {
	err := r.releaseExistingServiceAccount(ctx, conn)
	switch {
	case apierrors.IsNotFound(err):
		name := connbuilder.ExistingServiceAccount(conn)
		return r.reportMissingRef(ctx, conn, "ServiceAccount", name, monitoring.ReasonMissingServiceAccount), nil
	case err != nil:
		log.FromContext(ctx).Error(err, "failed to check the existing ServiceAccount")
		return nil, err
	}
	clearConditions(conn, monitoring.ReasonMissingServiceAccount)
	return nil, nil
}

// releaseExistingServiceAccount removes the Connector's owner reference from the existing
// ServiceAccount it uses, left from when the operator managed that ServiceAccount: with it, Kubernetes
// would delete the ServiceAccount together with the Connector. It returns a NotFound error when the
// ServiceAccount does not exist.
func (r *Reconciler) releaseExistingServiceAccount(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	name := connbuilder.ExistingServiceAccount(conn)
	if name == "" {
		return nil
	}
	sa := &corev1.ServiceAccount{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: conn.Namespace}, sa); err != nil {
		return err
	}
	if !metav1.IsControlledBy(sa, conn) {
		return nil
	}
	sa.OwnerReferences = slices.DeleteFunc(sa.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return ref.UID == conn.UID
	})
	// Its annotations belong to the user from now on, so a later takeover must not remove them.
	delete(sa.Annotations, appliedAnnotation)
	if err := r.Update(ctx, sa); err != nil {
		return err
	}
	log.FromContext(ctx).Info("released the ServiceAccount the Connector no longer manages", "serviceaccount", name)
	return nil
}

// reconcileChildResources reconciles the child resources (SA, Deployment, Service,
// NetworkPolicy, PDB, ServiceMonitor) for the given Connector.
func (r *Reconciler) reconcileChildResources(ctx context.Context, req ctrl.Request, conn *otilmv1alpha1.Connector, combinedChecksum string) error {
	if err := r.reconcileServiceAccount(ctx, conn); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	// The policy comes before the workload, so no workload is created when the apiserver refuses it.
	if err := r.reconcileNetworkPolicy(ctx, conn); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	if err := r.reconcileDeployment(ctx, conn, combinedChecksum); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	if err := r.reconcileService(ctx, conn); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	if err := r.reconcilePDB(ctx, conn); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	if err := r.reconcileServiceMonitor(ctx, conn); err != nil {
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return err
	}
	return nil
}

// reconcileServiceAccount creates or updates the ServiceAccount for the Connector, unless it uses
// an existing one.
func (r *Reconciler) reconcileServiceAccount(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	logger := log.FromContext(ctx)
	desiredSA := connbuilder.BuildServiceAccount(conn)
	if desiredSA == nil {
		return nil
	}
	connbuilder.ApplyCommonMetadata(desiredSA, conn, r.CommonMetadata)
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: desiredSA.Name, Namespace: desiredSA.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = desiredSA.Labels
		mergeAnnotations(sa, desiredSA)
		return ctrl.SetControllerReference(conn, sa, r.Scheme)
	}); err != nil {
		logger.Error(err, "failed to reconcile ServiceAccount")
		return err
	}
	return nil
}

// mergeAnnotations writes desired's annotations onto live and removes those an earlier pass wrote
// that are no longer desired. appliedAnnotation records the keys written, so annotations that the
// apiserver or a third party manages survive.
func mergeAnnotations(live, desired client.Object) {
	annotations := maps.Clone(live.GetAnnotations())
	if annotations == nil {
		annotations = map[string]string{}
	}
	for key := range strings.SplitSeq(annotations[appliedAnnotation], ",") {
		delete(annotations, key)
	}
	maps.Copy(annotations, desired.GetAnnotations())
	delete(annotations, appliedAnnotation)

	applied := slices.DeleteFunc(slices.Sorted(maps.Keys(desired.GetAnnotations())), func(key string) bool {
		return key == appliedAnnotation
	})
	if len(applied) > 0 {
		annotations[appliedAnnotation] = strings.Join(applied, ",")
	}
	live.SetAnnotations(annotations)
}

// reconcileDeployment creates or updates the Deployment for the Connector.
func (r *Reconciler) reconcileDeployment(ctx context.Context, conn *otilmv1alpha1.Connector, combinedChecksum string) error {
	logger := log.FromContext(ctx)
	desiredDeploy := connbuilder.BuildDeployment(conn, combinedChecksum)
	connbuilder.ApplyCommonMetadata(desiredDeploy, conn, r.CommonMetadata)
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: desiredDeploy.Name, Namespace: desiredDeploy.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		deploy.Labels = desiredDeploy.Labels
		mergeAnnotations(deploy, desiredDeploy)
		deploy.Spec.Replicas = desiredDeploy.Spec.Replicas
		deploy.Spec.Template = desiredDeploy.Spec.Template
		deploy.Spec.Strategy = desiredDeploy.Spec.Strategy
		// Selector is immutable; only set on create.
		if deploy.Spec.Selector == nil {
			deploy.Spec.Selector = desiredDeploy.Spec.Selector
		}
		return ctrl.SetControllerReference(conn, deploy, r.Scheme)
	}); err != nil {
		logger.Error(err, "failed to reconcile Deployment")
		return err
	}
	return nil
}

// reconcileService creates or updates the Service for the Connector.
func (r *Reconciler) reconcileService(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	logger := log.FromContext(ctx)
	desiredSvc := connbuilder.BuildService(conn)
	connbuilder.ApplyCommonMetadata(desiredSvc, conn, r.CommonMetadata)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: desiredSvc.Name, Namespace: desiredSvc.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = desiredSvc.Labels
		mergeAnnotations(svc, desiredSvc)
		svc.Spec.Type = desiredSvc.Spec.Type
		svc.Spec.Selector = desiredSvc.Spec.Selector
		svc.Spec.Ports = desiredSvc.Spec.Ports
		return ctrl.SetControllerReference(conn, svc, r.Scheme)
	}); err != nil {
		logger.Error(err, "failed to reconcile Service")
		return err
	}
	return nil
}

// errNetworkPolicyNotOwned stops CreateOrUpdate before it adopts a same-named NetworkPolicy the
// Connector does not control.
var errNetworkPolicyNotOwned = errors.New("the NetworkPolicy is not controlled by the Connector")

// reconcileNetworkPolicy creates or updates the Connector's NetworkPolicy, or deletes it when
// spec.networkPolicy.enabled is false. It only touches the policy the Connector controls: a
// same-named policy it does not control belongs to the user, stays as it is, and is reported with
// a Warning event while the setting is on.
func (r *Reconciler) reconcileNetworkPolicy(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	logger := log.FromContext(ctx)
	desired := connbuilder.BuildNetworkPolicy(conn, r.OperatorNamespace)
	if desired == nil {
		np := &networkingv1.NetworkPolicy{}
		key := types.NamespacedName{Name: connbuilder.ChildResourceName(conn), Namespace: conn.Namespace}
		if err := r.Get(ctx, key, np); err != nil || !metav1.IsControlledBy(np, conn) {
			return client.IgnoreNotFound(err)
		}
		return client.IgnoreNotFound(r.Delete(ctx, np))
	}
	connbuilder.ApplyCommonMetadata(desired, conn, r.CommonMetadata)

	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		if np.ResourceVersion != "" && !metav1.IsControlledBy(np, conn) {
			return errNetworkPolicyNotOwned
		}
		np.Labels = desired.Labels
		mergeAnnotations(np, desired)
		np.Spec = desired.Spec
		return ctrl.SetControllerReference(conn, np, r.Scheme)
	})
	switch {
	case errors.Is(err, errNetworkPolicyNotOwned):
		r.Recorder.Eventf(conn, corev1.EventTypeWarning, monitoring.ReasonNetworkPolicyNotOwned,
			"NetworkPolicy %q is not owned by this Connector; leaving it untouched", np.Name)
		return nil
	case err != nil:
		logger.Error(err, "failed to reconcile NetworkPolicy")
		return err
	}
	return nil
}

// reconcilePDB creates, updates, or deletes the PodDisruptionBudget for the Connector.
func (r *Reconciler) reconcilePDB(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	logger := log.FromContext(ctx)
	desiredPDB := connbuilder.BuildPDB(conn)
	if desiredPDB != nil {
		connbuilder.ApplyCommonMetadata(desiredPDB, conn, r.CommonMetadata)
		pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: desiredPDB.Name, Namespace: desiredPDB.Namespace}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, pdb, func() error {
			pdb.Labels = desiredPDB.Labels
			mergeAnnotations(pdb, desiredPDB)
			pdb.Spec.MinAvailable = desiredPDB.Spec.MinAvailable
			pdb.Spec.MaxUnavailable = desiredPDB.Spec.MaxUnavailable
			pdb.Spec.Selector = desiredPDB.Spec.Selector
			return ctrl.SetControllerReference(conn, pdb, r.Scheme)
		}); err != nil {
			logger.Error(err, "failed to reconcile PDB")
			return err
		}
		return nil
	}

	// Delete PDB if it exists and is no longer needed.
	pdb := &policyv1.PodDisruptionBudget{}
	pdbKey := types.NamespacedName{Name: connbuilder.ChildResourceName(conn), Namespace: conn.Namespace}
	if err := r.Get(ctx, pdbKey, pdb); err == nil {
		if err := r.Delete(ctx, pdb); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to delete PDB")
			return err
		}
	}
	return nil
}

// reconcileServiceMonitor creates, updates, or deletes the ServiceMonitor for the Connector. It
// does nothing while the ServiceMonitor CRD is not served: no ServiceMonitor can exist then, and a
// lookup would make the RESTMapper rediscover the API group outside the reconcile's context,
// which can hold the manager's shutdown until the discovery request times out.
func (r *Reconciler) reconcileServiceMonitor(ctx context.Context, conn *otilmv1alpha1.Connector) error {
	logger := log.FromContext(ctx)
	desiredSM := connbuilder.BuildServiceMonitor(conn)
	served, err := r.serviceMonitorServed(ctx, desiredSM != nil)
	if err != nil {
		return err
	}
	if !served {
		if desiredSM != nil {
			logger.Info("ServiceMonitor CRD not installed, skipping ServiceMonitor creation")
		}
		return nil
	}
	if desiredSM != nil {
		connbuilder.ApplyCommonMetadata(desiredSM, conn, r.CommonMetadata)
		sm := &monitoringv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Name: desiredSM.Name, Namespace: desiredSM.Namespace}}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sm, func() error {
			sm.Labels = desiredSM.Labels
			mergeAnnotations(sm, desiredSM)
			sm.Spec = desiredSM.Spec
			return ctrl.SetControllerReference(conn, sm, r.Scheme)
		}); err != nil {
			// If ServiceMonitor CRD is not installed, log a warning and continue.
			if meta.IsNoMatchError(err) {
				logger.Info("ServiceMonitor CRD not installed, skipping ServiceMonitor creation")
				return nil
			}
			logger.Error(err, "failed to reconcile ServiceMonitor")
			return err
		}
		return nil
	}

	// Delete ServiceMonitor if it exists and is no longer needed.
	sm := &monitoringv1.ServiceMonitor{}
	smKey := types.NamespacedName{Name: connbuilder.ChildResourceName(conn), Namespace: conn.Namespace}
	if err := r.Get(ctx, smKey, sm); err == nil {
		if err := r.Delete(ctx, sm); err != nil && !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to delete ServiceMonitor")
			// Non-fatal: don't return error for optional resource.
		}
	}
	return nil
}

// serviceMonitorServed reports whether the ServiceMonitor CRD is served. A failed check is an
// error only when a ServiceMonitor is wanted or the reconcile's context has ended: removing a
// stale ServiceMonitor is best-effort for an optional resource, so it just waits for a later pass.
func (r *Reconciler) serviceMonitorServed(ctx context.Context, wanted bool) (bool, error) {
	served, err := capabilities.New(r.RESTMapper()).AvailableContext(ctx, serviceMonitorGK, "v1")
	if err == nil {
		return served, nil
	}
	if !wanted && ctx.Err() == nil {
		log.FromContext(ctx).Error(err, "failed to detect the ServiceMonitor CRD, skipping ServiceMonitor cleanup")
		return false, nil
	}
	return false, fmt.Errorf("detecting the ServiceMonitor CRD: %w", err)
}

// saveRunning stores the status of a connector that just became Running and emits the event, before
// the health check and the registration, which can each take up to their timeout. It returns the
// phase the apiserver now holds. An earlier registration failure stays in the stored status until
// the registration ends: a pass that stops before then would lose it.
func (r *Reconciler) saveRunning(ctx context.Context, conn *otilmv1alpha1.Connector, previousPhase otilmv1alpha1.ConnectorPhase, previousFailure *metav1.Condition) (otilmv1alpha1.ConnectorPhase, error) {
	if conn.Status.Phase != otilmv1alpha1.ConnectorPhaseRunning || previousPhase == conn.Status.Phase {
		return previousPhase, nil
	}
	stored := conn.DeepCopy()
	keepRegistrationFailure(stored, previousFailure)
	if err := r.Status().Update(ctx, stored); err != nil {
		return previousPhase, err
	}
	conn.ResourceVersion = stored.ResourceVersion
	r.emitPhaseTransitionEvents(conn, previousPhase)
	return conn.Status.Phase, nil
}

// updateDeploymentStatus checks the Deployment status and sets the appropriate
// phase and conditions on the Connector. Returns the current Deployment.
func (r *Reconciler) updateDeploymentStatus(ctx context.Context, req ctrl.Request, conn *otilmv1alpha1.Connector) (*appsv1.Deployment, error) {
	logger := log.FromContext(ctx)
	var currentDeploy appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Name: connbuilder.ChildResourceName(conn), Namespace: conn.Namespace}, &currentDeploy); err != nil {
		logger.Error(err, "failed to get Deployment status")
		monitoring.ReconciliationsTotal.WithLabelValues(req.Name, req.Namespace, "error").Inc()
		return nil, err
	}

	var desiredReplicas int32 = 1
	if currentDeploy.Spec.Replicas != nil {
		desiredReplicas = *currentDeploy.Spec.Replicas
	}
	readyReplicas := currentDeploy.Status.ReadyReplicas

	r.setDeploymentPhase(conn, desiredReplicas, readyReplicas, &currentDeploy)

	return &currentDeploy, nil
}

// setDeploymentPhase updates phase and conditions based on replica counts.
func (r *Reconciler) setDeploymentPhase(conn *otilmv1alpha1.Connector, desiredReplicas, readyReplicas int32, deploy *appsv1.Deployment) {
	if desiredReplicas > 0 {
		clearConditions(conn, reasonScaledToZero)
	}
	switch {
	case desiredReplicas == 0:
		r.setPhaseScaledDown(conn)

	case readyReplicas == desiredReplicas:
		r.setPhaseRunning(conn, readyReplicas, desiredReplicas)

	case readyReplicas < desiredReplicas && readyReplicas > 0:
		conn.Status.Phase = otilmv1alpha1.ConnectorPhaseUpdating
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               condProgressing,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: conn.Generation,
			Reason:             "RolloutInProgress",
			Message:            fmt.Sprintf("%d/%d replicas ready", readyReplicas, desiredReplicas),
		})

	case readyReplicas == 0:
		r.setPhaseForZeroReady(conn, desiredReplicas, deploy)
	}
}

// setPhaseScaledDown sets the settled phase of a connector with zero desired replicas. It clears
// Degraded: no later pass is scheduled that could clear a failure from before.
func (r *Reconciler) setPhaseScaledDown(conn *otilmv1alpha1.Connector) {
	conn.Status.Phase = otilmv1alpha1.ConnectorPhaseScaledDown
	for _, conditionType := range []string{condAvailable, condProgressing, condDegraded} {
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               conditionType,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: conn.Generation,
			Reason:             reasonScaledToZero,
			Message:            "spec.replicas is 0",
		})
	}
}

// clearConditions removes the conditions left with a reason that no longer applies. Until the first
// replica is ready, the phases of a starting connector do not set them all.
func clearConditions(conn *otilmv1alpha1.Connector, reason string) {
	for _, conditionType := range []string{condAvailable, condProgressing, condDegraded} {
		condition := meta.FindStatusCondition(conn.Status.Conditions, conditionType)
		if condition != nil && condition.Reason == reason {
			meta.RemoveStatusCondition(&conn.Status.Conditions, conditionType)
		}
	}
}

// setPhaseRunning sets the phase to Running with all associated conditions.
func (r *Reconciler) setPhaseRunning(conn *otilmv1alpha1.Connector, readyReplicas, desiredReplicas int32) {
	conn.Status.Phase = otilmv1alpha1.ConnectorPhaseRunning
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condAvailable,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: conn.Generation,
		Reason:             "AllReplicasReady",
		Message:            fmt.Sprintf("%d/%d replicas ready", readyReplicas, desiredReplicas),
	})
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condProgressing,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: conn.Generation,
		Reason:             "DeploymentComplete",
		Message:            "Deployment rollout complete",
	})
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condDegraded,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: conn.Generation,
		Reason:             "Running",
		Message:            "Connector is running normally",
	})
}

// setPhaseForZeroReady sets phase when no replicas are ready — either Failed
// (when ReplicaFailure detected) or Deploying (still starting up).
func (r *Reconciler) setPhaseForZeroReady(conn *otilmv1alpha1.Connector, desiredReplicas int32, deploy *appsv1.Deployment) {
	failed := false
	for _, cond := range deploy.Status.Conditions {
		if cond.Type == appsv1.DeploymentReplicaFailure && cond.Status == corev1.ConditionTrue {
			failed = true
			break
		}
	}
	if failed {
		conn.Status.Phase = otilmv1alpha1.ConnectorPhaseFailed
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               condDegraded,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: conn.Generation,
			Reason:             "ReplicaFailure",
			Message:            "Deployment pods are failing",
		})
		// A Failed connector is not available — without this, a connector that was
		// once Running would keep Available=True forever while Failed.
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               condAvailable,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: conn.Generation,
			Reason:             "ReplicaFailure",
			Message:            "Deployment pods are failing",
		})
	} else {
		conn.Status.Phase = otilmv1alpha1.ConnectorPhaseDeploying
		meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
			Type:               condProgressing,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: conn.Generation,
			Reason:             "WaitingForReplicas",
			Message:            fmt.Sprintf("0/%d replicas ready", desiredReplicas),
		})
	}
}

// reconcileHealthCondition removes the Healthy condition for a disabled check. Otherwise it sets
// the condition from a check of a Running connector, or to Unknown with reason NotRunning.
func (r *Reconciler) reconcileHealthCondition(ctx context.Context, conn *otilmv1alpha1.Connector) {
	healthCheck := connbuilder.ResolveHealthCheck(conn)
	if !healthCheck.Enabled {
		meta.RemoveStatusCondition(&conn.Status.Conditions, condHealthy)
		return
	}
	verdict := connectorhealth.Verdict{
		Status:  metav1.ConditionUnknown,
		Reason:  reasonNotRunning,
		Message: fmt.Sprintf("connector phase is %s", conn.Status.Phase),
	}
	if conn.Status.Phase == otilmv1alpha1.ConnectorPhaseRunning {
		checkCtx, cancel := context.WithTimeout(ctx, healthCheck.Timeout)
		defer cancel()
		verdict = connectorhealth.Check(checkCtx, r.healthClient(), connbuilder.ServiceEndpoint(conn), healthCheck.Paths)
	}
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condHealthy,
		Status:             verdict.Status,
		ObservedGeneration: conn.Generation,
		Reason:             verdict.Reason,
		Message:            verdict.Message,
	})
}

func healthCheckRequeue(conn *otilmv1alpha1.Connector) ctrl.Result {
	healthCheck := connbuilder.ResolveHealthCheck(conn)
	if !healthCheck.Enabled {
		return ctrl.Result{}
	}
	return ctrl.Result{RequeueAfter: healthCheck.Period}
}

// defaultHealthClient is the production client, shared by every Reconciler without a HealthClient.
var defaultHealthClient = sync.OnceValue(connectorhealth.NewHTTPClient)

func (r *Reconciler) healthClient() *http.Client {
	if r.HealthClient != nil {
		return r.HealthClient
	}
	return defaultHealthClient()
}

// emitPhaseTransitionEvents emits Kubernetes events for notable phase transitions.
func (r *Reconciler) emitPhaseTransitionEvents(conn *otilmv1alpha1.Connector, previousPhase otilmv1alpha1.ConnectorPhase) {
	switch previousPhase {
	case "", otilmv1alpha1.ConnectorPhasePending:
		if conn.Status.Phase == otilmv1alpha1.ConnectorPhaseRunning {
			r.Recorder.Event(conn, corev1.EventTypeNormal, monitoring.ReasonDeployed, "Connector deployed successfully")
		}
	case otilmv1alpha1.ConnectorPhaseFailed, otilmv1alpha1.ConnectorPhaseUpdating, otilmv1alpha1.ConnectorPhaseDeploying:
		if conn.Status.Phase == otilmv1alpha1.ConnectorPhaseRunning {
			r.Recorder.Event(conn, corev1.EventTypeNormal, monitoring.ReasonRecovered, "Connector recovered and is now running")
		}
	}
	if previousPhase != "" && previousPhase != conn.Status.Phase && conn.Status.Phase == otilmv1alpha1.ConnectorPhaseUpdating {
		r.Recorder.Event(conn, corev1.EventTypeNormal, monitoring.ReasonUpdated, "Connector spec changed, updating")
	}
	if conn.Status.Phase == otilmv1alpha1.ConnectorPhaseFailed {
		r.Recorder.Event(conn, corev1.EventTypeWarning, monitoring.ReasonDegraded, "Connector is in a degraded state")
	}
}

// checksumResult holds the outcome of a single ref checksum computation.
type checksumResult struct {
	key      string
	checksum string
}

// reportMissingRef marks the Connector as Failed because an object it references does not exist,
// saves the status and returns the requeue result.
func (r *Reconciler) reportMissingRef(ctx context.Context, conn *otilmv1alpha1.Connector, refKind, name, missingReason string) *ctrl.Result {
	logger := log.FromContext(ctx)
	logger.Info("referenced "+refKind+" not found", strings.ToLower(refKind), name)
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condDegraded,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: conn.Generation,
		Reason:             missingReason,
		Message:            fmt.Sprintf(msgRefNotFound, refKind, name),
	})
	conn.Status.Phase = otilmv1alpha1.ConnectorPhaseFailed
	meta.SetStatusCondition(&conn.Status.Conditions, metav1.Condition{
		Type:               condAvailable,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: conn.Generation,
		Reason:             missingReason,
		Message:            fmt.Sprintf(msgRefNotFound, refKind, name),
	})
	r.Recorder.Eventf(conn, corev1.EventTypeWarning, missingReason, msgRefNotFound, refKind, name)
	r.reconcileHealthCondition(ctx, conn)
	if statusErr := r.Status().Update(ctx, conn); statusErr != nil {
		logger.Error(statusErr, "failed to update status for missing "+strings.ToLower(refKind))
	}
	monitoring.ReconciliationsTotal.WithLabelValues(conn.Name, conn.Namespace, "requeue").Inc()
	return &ctrl.Result{RequeueAfter: requeueDelay}
}

// computeRefChecksums fetches each referenced object and computes its checksum.
// refKind is "Secret" or "ConfigMap" (used for log messages and status).
// names are the ref names, fetchAndChecksum fetches the object and returns its checksum.
func (r *Reconciler) computeRefChecksums(
	ctx context.Context,
	conn *otilmv1alpha1.Connector,
	refKind string,
	names []string,
	fetchAndChecksum func(name string) (string, error),
	missingReason string,
) ([]checksumResult, *ctrl.Result, error) {
	var results []checksumResult

	for _, name := range names {
		cs, err := fetchAndChecksum(name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, r.reportMissingRef(ctx, conn, refKind, name, missingReason), nil
			}
			return nil, nil, err
		}
		results = append(results, checksumResult{key: strings.ToLower(refKind) + "/" + name, checksum: cs})
	}
	return results, nil, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&otilmv1alpha1.Connector{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.findConnectorsForSecret)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.findConnectorsForConfigMap)).
		Watches(&corev1.ServiceAccount{}, handler.EnqueueRequestsFromMapFunc(r.findConnectorsForServiceAccount)).
		Complete(r)
}
