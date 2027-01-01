/*
 * Copyright (c) 2020, 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * http://oss.oracle.com/licenses/upl.
 */

package statefulset

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	coh "github.com/oracle/coherence-operator/api/v1"
	"github.com/oracle/coherence-operator/controllers/reconciler"
	"github.com/oracle/coherence-operator/pkg/clients"
	"github.com/oracle/coherence-operator/pkg/events"
	"github.com/oracle/coherence-operator/pkg/operator"
	"github.com/oracle/coherence-operator/pkg/patching"
	"github.com/oracle/coherence-operator/pkg/probe"
	"github.com/oracle/coherence-operator/pkg/utils"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// The name of this controller. This is used in events, log messages, etc.
	controllerName = "controllers.StatefulSet"

	CreateMessage        string = "successfully created StatefulSet for Coherence resource '%s'"
	FailedToScaleMessage string = "failed to scale Coherence resource %s from %d to %d due to error\n%s"
	FailedToPatchMessage string = "failed to patch Coherence resource %s due to error\n%s"

	EventReasonScale string = "Scaling"

	statusHaRetryEnv = "STATUS_HA_RETRY"

	lastAppliedConfigAnnotation string = "kubectl.kubernetes.io/last-applied-configuration"
)

// blank assignment to verify that ReconcileStatefulSet implements reconcile.Reconciler.
// If the `reconcile.Reconciler` API was to change then we'd get a compile error here.
var _ reconcile.Reconciler = &ReconcileStatefulSet{}

var log = logf.Log.WithName(controllerName)

// NewStatefulSetReconciler returns a new StatefulSet reconciler.
func NewStatefulSetReconciler(mgr manager.Manager, cs clients.ClientSet) reconciler.SecondaryResourceReconciler {
	// Parse the StatusHA retry time from the
	retry := time.Minute
	s := os.Getenv(statusHaRetryEnv)
	if s != "" {
		d, err := parseStatusHaRetry(s)
		if err == nil {
			retry = d
		} else {
			log.Info(fmt.Sprintf("Warning: The value of %s env-var is not a valid duration using default retry time", statusHaRetryEnv), "EnvVar", d.String(), "Default", retry.String())
		}
	}

	r := &ReconcileStatefulSet{
		ReconcileSecondaryResource: reconciler.ReconcileSecondaryResource{
			Kind:     coh.ResourceTypeStatefulSet,
			Template: &appsv1.StatefulSet{},
		},
		statusHARetry: retry,
	}

	r.SetCommonReconciler(controllerName, mgr, cs)
	return r
}

type ReconcileStatefulSet struct {
	reconciler.ReconcileSecondaryResource
	statusHARetry time.Duration
}

func (in *ReconcileStatefulSet) GetReconciler() reconcile.Reconciler { return in }

// Reconcile reads that state of the Services for a deployment and makes changes based on the
// state read and the desired state based on the parent Coherence resource.
func (in *ReconcileStatefulSet) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	// Attempt to lock the requested resource. If the resource is locked then another
	// request for the same resource is already in progress so requeue this one.
	if ok := in.Lock(request); !ok {
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}
	// Make sure that the request is unlocked when this method exits
	defer in.Unlock(request)

	storage, err := utils.NewStorage(request.NamespacedName, in.GetManager(), in.GetPatcher())
	if err != nil {
		return reconcile.Result{}, err
	}

	result, err := in.ReconcileAllResourceOfKind(ctx, request, nil, storage)
	return result, err
}

// ReconcileAllResourceOfKind will process the specified reconcile request for the specified deployment.
// The previous state being reconciled can be obtained from the storage parameter.
func (in *ReconcileStatefulSet) ReconcileAllResourceOfKind(ctx context.Context, request reconcile.Request, deployment coh.CoherenceResource, storage utils.Storage) (reconcile.Result, error) {
	result := reconcile.Result{}

	if storage.IsJob(request) {
		// Nothing to do, running as a Job instead of a StatefulSet
		return result, nil
	}

	logger := in.GetLog().WithValues("Namespace", request.Namespace, "Name", request.Name)
	logger.Info("Reconciling StatefulSet")

	// Fetch the StatefulSet's current state
	stsCurrent, stsExists, err := in.MaybeFindStatefulSet(ctx, request.Namespace, request.Name)
	if err != nil {
		logger.Info("Finished reconciling StatefulSet. Error getting StatefulSet", "error", err.Error())
		in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeWarning, reconciler.EventReasonReconciling, "ReconcileStatefulSet",
			"error getting StatefulSet %s, %s", request.Name, err.Error())
		return result, errors.Wrapf(err, "getting StatefulSet %s/%s", request.Namespace, request.Name)
	}

	if stsExists && stsCurrent.GetDeletionTimestamp() != nil {
		logger.Info("Finished reconciling StatefulSet. The StatefulSet is being deleted")
		// The StatefulSet exists but is being deleted
		return result, nil
	}

	if stsExists && deployment == nil {
		// find the owning Coherence resource
		if deployment, err = in.FindOwningCoherenceResource(ctx, stsCurrent); err != nil {
			logger.Info("Finished reconciling StatefulSet. Error finding parent Coherence resource", "error", err.Error())
			in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeWarning, reconciler.EventReasonReconciling, "ReconcileStatefulSet",
				"finding parent Coherence resource %s, %s", request.Name, err.Error())
			return reconcile.Result{}, err
		}
	}

	if c, ok := deployment.(*coh.Coherence); ok && c != nil && stsExists {
		if handled, result, err := ReconcileDrain(ctx, in.GetManager(), c); handled {
			return result, err
		}
		// A secondary event may carry a stale scale or an old stored spec.
		if c.Drain() != nil && c.GetReplicas() < in.getReplicas(stsCurrent) {
			return reconcile.Result{RequeueAfter: time.Second}, nil
		}
	}
	switch {
	case deployment == nil || deployment.GetReplicas() == 0:
		// The Coherence resource does not exist, or it exists and is scaling down to zero replicas
		if stsExists {
			// The StatefulSet does exist though, so it needs to be deleted.
			if deployment != nil {
				// If we get here, we must be scaling down to zero as the Coherence resource exists
				// If the Coherence resource did not exist then service suspension already happened
				// when the Coherence resource was deleted.
				logger.Info("Scaling down to zero")
				in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, reconciler.EventReasonScaling, "ScaleStatefulSet",
					"scaling statefuleset %s down to zero", request.Name)
				err = in.UpdateDeploymentStatusActionsState(ctx, request.NamespacedName, false)
				// TODO: what to do with error?
				if err != nil {
					logger.Info("Error updating deployment status", "error", err.Error())
				}
				stsSpec, _ := deployment.GetStatefulSetSpec()
				if (stsSpec.Scaling == nil || stsSpec.Scaling.Drain == nil) && stsSpec.IsSuspendServicesOnShutdown() {
					in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, reconciler.EventReasonScaling, "SuspendServices",
						"suspending Coherence services in statefuleset %s", request.Name)
					// we are scaling down to zero and suspend services flag is true, so suspend services
					suspended, suspendErr := in.suspendServices(ctx, deployment, stsCurrent)
					switch suspended {
					case probe.ServiceSuspendFailed:
						in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeWarning, reconciler.EventReasonScaling, "SuspendServices",
							"failed suspending Coherence services in statefuleset %s: %s", request.Name, suspendErr.Error())
						return reconcile.Result{RequeueAfter: time.Minute}, suspendErr
					case probe.ServiceSuspendSkipped:
						logger.Info("skipping suspension of Coherence services prior to deletion of StatefulSet")
						in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, reconciler.EventReasonScaling, "SuspendServices",
							"skipped suspended Coherence services in statefuleset %s", request.Name)
					case probe.ServiceSuspendSuccessful:
						in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, reconciler.EventReasonScaling, "SuspendServices",
							"suspended Coherence services in statefuleset %s", request.Name)
					}
				}
			}
			// delete the StatefulSet
			err = in.Delete(ctx, request.Namespace, request.Name, logger)
		} else {
			// The StatefulSet and parent resource has been deleted so no more to do
			_, err = in.updateDeploymentStatus(ctx, request)
			logger.Info("Finished reconciling StatefulSet")
			return reconcile.Result{}, err
		}
	case !stsExists:
		// StatefulSet does not exist but deployment does so create the StatefulSet (checking any start quorum)
		result, err = in.createStatefulSet(ctx, deployment, storage, logger)
	default:
		// Both StatefulSet and deployment exists so this is maybe an update
		result, err = in.updateStatefulSet(ctx, deployment, stsCurrent, storage, logger)
	}

	var updated *coh.Coherence
	if err == nil {
		if updated, err = in.updateDeploymentStatus(ctx, request); err == nil {
			if updated.Status.Phase == coh.ConditionTypeReady && !updated.Status.ActionsExecuted && deployment.GetReplicas() != 0 {
				in.execActions(ctx, stsCurrent, deployment)
				err = in.UpdateDeploymentStatusActionsState(ctx, request.NamespacedName, true)
			}
		}
	}

	if err == nil {
		logger.Info("Finished reconciling StatefulSet", "RequeueAfter", result.RequeueAfter)
	} else {
		logger.Info("Finished reconciling StatefulSet with error", "Error", err.Error())
	}
	return result, err
}

// execActions executes actions
func (in *ReconcileStatefulSet) execActions(ctx context.Context, sts *appsv1.StatefulSet, deployment coh.CoherenceResource) {
	spec, found := deployment.GetStatefulSetSpec()
	if found {
		coherenceProbe := probe.CoherenceProbe{
			Client:        in.GetClient(),
			Config:        in.GetManager().GetConfig(),
			EventRecorder: events.NewOwnedEventRecorder(deployment, in.GetEventRecorder()),
		}

		for _, action := range spec.Actions {
			if action.Probe != nil {
				if ok := coherenceProbe.ExecuteProbe(ctx, sts, deployment.GetWkaServiceName(), action.Probe); !ok {
					log.Info("Action probe execution failed.", "probe", action.Probe)
				}
			}
			if action.Job != nil {
				job := buildActionJob(action.Name, action.Job, deployment)
				if err := in.GetClient().Create(ctx, job); err != nil {
					log.Info("Action job creation failed", "error", err.Error())
				} else {
					log.Info(fmt.Sprintf("Created action job '%s'", job.Name))
				}
			}
		}
	}
}

// buildActionJob creates job based on ActionJob config
func buildActionJob(actionName string, actionJob *coh.ActionJob, deployment coh.CoherenceResource) *batchv1.Job {
	generateName := deployment.GetName() + "-"
	if actionName := strings.TrimSpace(actionName); actionName != "" {
		generateName = generateName + actionName + "-"
	}

	gvk := deployment.GetObjectKind().GroupVersionKind()

	job := &batchv1.Job{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Job",
			APIVersion: "batch/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Labels:       actionJob.Labels,
			Annotations:  actionJob.Annotations,
			GenerateName: generateName,
			Namespace:    deployment.GetNamespace(),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         deployment.GetAPIVersion(),
					Kind:               gvk.Kind,
					Name:               deployment.GetName(),
					UID:                deployment.GetUID(),
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(false),
				},
			},
		},
		Spec: actionJob.Spec,
	}
	return job
}

func (in *ReconcileStatefulSet) createStatefulSet(ctx context.Context, deployment coh.CoherenceResource, storage utils.Storage, logger logr.Logger) (reconcile.Result, error) {
	logger.Info("Creating StatefulSet")

	ok, reason := in.CanCreate(ctx, deployment)

	if !ok {
		// start quorum not met, send event and update deployment status
		in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, "Waiting", "StartQuorum", reason)
		_ = in.UpdateCoherenceStatusCondition(ctx, deployment.GetNamespacedName(), coh.Condition{
			Type:    coh.ConditionTypeWaiting,
			Status:  corev1.ConditionTrue,
			Reason:  "StatusQuorum",
			Message: reason,
		})
		return reconcile.Result{RequeueAfter: time.Second * 30}, nil
	}

	err := in.Create(ctx, deployment.GetName(), storage, logger)
	if err == nil {
		// ensure that the deployment has a Created status
		err := in.UpdateCoherenceStatusPhase(ctx, deployment.GetNamespacedName(), coh.ConditionTypeCreated)
		if err != nil {
			return reconcile.Result{}, errors.Wrap(err, "updating deployment status")
		}

		// send a successful creation event
		msg := fmt.Sprintf(CreateMessage, deployment.GetName())
		in.GetEventRecorder().Eventf(deployment, nil, corev1.EventTypeNormal, reconciler.EventReasonCreated, "CreateStatefulSet", msg)
	}

	logger.Info("Created statefulSet")
	return reconcile.Result{}, err
}

func (in *ReconcileStatefulSet) updateStatefulSet(ctx context.Context, deployment coh.CoherenceResource, current *appsv1.StatefulSet, storage utils.Storage, logger logr.Logger) (reconcile.Result, error) {
	var err error
	result := reconcile.Result{}

	// get the desired resource state from the store
	resource, found := storage.GetLatest().GetResource(coh.ResourceTypeStatefulSet, current.Name)
	if !found {
		// Desired state not found requeue and the request should sort itself out next time around
		logger.Info("Cannot locate desired state for StatefulSet, possibly a deletion, re-queuing request")
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}
	if resource.IsDelete() {
		// we should never get here, requeue and the request should sort itself out next time around
		logger.Info("In update path for StatefulSet, but is a deletion - re-queuing request")
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}

	desired := resource.Spec.(*appsv1.StatefulSet)
	desiredReplicas := in.getReplicas(desired)
	currentReplicas := in.getReplicas(current)

	if c, ok := deployment.(*coh.Coherence); ok && c.Drain() != nil && desiredReplicas < currentReplicas {
		return reconcile.Result{RequeueAfter: time.Second}, nil
	}
	if currentReplicas != desiredReplicas {
		// If scaling and the existing StatefulSet was created by an earlier Operator version then we
		// patch the StatefulSet rather than scale. This will stop an instant upgrade of the Pods.
		if in.IsVersionAnnotationEqualOrBefore(current, "3.4.3") {
			if desired.Spec.UpdateStrategy.RollingUpdate == nil {
				desired.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
			}
			desired.Spec.UpdateStrategy.RollingUpdate.Partition = &currentReplicas
			desired.Annotations[coh.AnnotationOperatorVersion] = operator.GetVersion()
			if currentReplicas < desiredReplicas {
				// Scaling up
				// set the rolling upgrade partition to the current replica count so any
				// existing Pods should not be changed
				result, err = in.patchAndScaleStatefulSet(ctx, deployment, current, desired, storage, logger)
				// nothing left to do so return
				return result, err
			}
			// else scaling down, patch with the current replicas then requeue to trigger the scale
			result, err = in.patchStatefulSet(ctx, deployment, current, desired, storage, logger)
			if err != nil {
				return result, err
			}
		}

		// do the scale
		_, err = in.scale(ctx, deployment, current, currentReplicas, desiredReplicas)
		// requeue the request so that we do any upgrade next time around
		result.RequeueAfter = time.Minute
	} else {
		// just an update
		result, err = in.patchStatefulSet(ctx, deployment, current, desired, storage, logger)
	}

	return result, err
}

// Patch the StatefulSet if required, but do not change the replica count, returning a bool to indicate whether a patch was applied.
func (in *ReconcileStatefulSet) patchStatefulSet(ctx context.Context, deployment coh.CoherenceResource, current, desired *appsv1.StatefulSet, storage utils.Storage, logger logr.Logger) (reconcile.Result, error) {
	return in.maybePatchStatefulSet(ctx, deployment, current, desired, storage, false, logger)
}

// Patch the StatefulSet if required, including allowing scaling, returning a bool to indicate whether a patch was applied.
func (in *ReconcileStatefulSet) patchAndScaleStatefulSet(ctx context.Context, deployment coh.CoherenceResource, current, desired *appsv1.StatefulSet, storage utils.Storage, logger logr.Logger) (reconcile.Result, error) {
	return in.maybePatchStatefulSet(ctx, deployment, current, desired, storage, true, logger)
}

// Patch the StatefulSet if required, returning a bool to indicate whether a patch was applied.
func (in *ReconcileStatefulSet) maybePatchStatefulSet(ctx context.Context, deployment coh.CoherenceResource, current, desired *appsv1.StatefulSet, storage utils.Storage, allowScale bool, logger logr.Logger) (reconcile.Result, error) {
	hashMatches := in.HashLabelsMatch(current, storage)
	in.GetLog().Info("Maybe patching stateful set, checked hash", "Match", hashMatches, "namespace", current.GetNamespace(), "name", current.GetName())
	if hashMatches {
		// Nothing to patch, see if we need to do a rolling upgrade of Pods
		// if the Operator is controlling the upgrade
		p := probe.CoherenceProbe{Client: in.GetClient(), Config: in.GetManager().GetConfig()}
		strategy := GetUpgradeStrategy(deployment, p)
		if strategy.IsOperatorManaged() {
			// The Operator is managing the rolling upgrade, not the StatefulSet
			in.GetLog().Info("Operator managed upgrade", "namespace", current.GetNamespace(), "name", current.GetName())
			if current.Spec.Replicas == nil {
				// The StatefulSet replicas is nil (which should never actually be the case using the Operator,
				// but someone could have manually hacked it). In this case a StatefulSet defaults to a
				// single replica.
				if current.Status.ReadyReplicas != 1 || current.Status.CurrentReplicas != 1 {
					// The StatefulSet has a single replica which is not ready, so nothing to do...
					return reconcile.Result{}, nil
				}
			} else {
				// Check whether the updated replica count matches the ready replica count
				replicas := *current.Spec.Replicas
				if (current.Status.CurrentReplicas+current.Status.UpdatedReplicas) != replicas || current.Status.ReadyReplicas != replicas {
					// Not all the updated Pods are ready so nothing else to do...
					return reconcile.Result{}, nil
				}
			}

			if current.Status.CurrentRevision == current.Status.UpdateRevision {
				// The StatefulSet is fully updated, nothing else to fo
				return reconcile.Result{}, nil
			}

			// If we get here there are still Pods to be updated
			in.GetLog().Info("Operator managed upgrade, starting rolling upgrade", "namespace", current.GetNamespace(), "name", current.GetName())
			return strategy.RollingUpgrade(ctx, current, deployment.GetWkaServiceName(), in.GetClientSet().KubeClient)
		}
		// nothing to do...
		return reconcile.Result{}, nil
	}

	resource, _ := storage.GetPrevious().GetResource(coh.ResourceTypeStatefulSet, current.GetName())
	original := &appsv1.StatefulSet{}

	// save the replica counts before we remove the status
	readyReplicas := current.Status.ReadyReplicas
	currentReplicas := in.getReplicas(current)

	if resource.IsPresent() {
		err := resource.As(original)
		if err != nil {
			return in.HandleErrAndRequeue(ctx, err, deployment, fmt.Sprintf(FailedToPatchMessage, deployment.GetName(), err.Error()), logger)
		}
	} else {
		// there was no previous
		original = desired
	}

	errorList := coh.ValidateStatefulSetUpdate(desired, original)
	if len(errorList) > 0 {
		msg := fmt.Sprintf("upddates to the statefuleset would have been invalid, the update will not be re-queued: %v", errorList)
		evts := in.GetEventRecorder()
		evts.Eventf(deployment, nil, corev1.EventTypeWarning, reconciler.EventReasonUpdated, "ValidateStatefulSetUpdate", msg)
		return reconcile.Result{}, errors.New(msg)
	}

	// Replicas is normally handled by scaling, so we set the desired replicas to match the current replicas
	// but in some Operator upgrade scenarios it is allowed
	if !allowScale {
		desired.Spec.Replicas = current.Spec.Replicas
		original.Spec.Replicas = current.Spec.Replicas
	}

	// We NEVER patch finalizers
	original.Finalizers = current.Finalizers
	desired.Finalizers = current.Finalizers

	// We need to ensure we do not create a patch due to differences in
	// StatefulSet Status, so we blank out the status fields
	desired.Status = appsv1.StatefulSetStatus{}
	current.Status = appsv1.StatefulSetStatus{}
	original.Status = appsv1.StatefulSetStatus{}

	// The VolumeClaimTemplates of a StatefulSet cannot be changed so blank them out for the patch
	// The validation web-hook should have rejected any invalid updates but this ensures that
	// we do not try to patch PV claims
	desired.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{}
	current.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{}
	original.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{}

	// K8s does not allow the entry point (command) and arguments cannot be patched
	// So we ignore these even if they have been changed
	desired.Spec.Template.Spec.Containers[0].Command = []string{}
	current.Spec.Template.Spec.Containers[0].Command = []string{}
	original.Spec.Template.Spec.Containers[0].Command = []string{}
	desired.Spec.Template.Spec.Containers[0].Args = []string{}
	current.Spec.Template.Spec.Containers[0].Args = []string{}
	original.Spec.Template.Spec.Containers[0].Args = []string{}

	// do not patch the annotation "kubectl.kubernetes.io/last-applied-configuration"
	delete(desired.Annotations, lastAppliedConfigAnnotation)
	delete(original.Annotations, lastAppliedConfigAnnotation)
	delete(current.Annotations, lastAppliedConfigAnnotation)

	desiredPodSpec := desired.Spec.Template
	currentPodSpec := current.Spec.Template
	originalPodSpec := original.Spec.Template

	// ensure we do not patch any fields that may be set by a previous version of the Operator
	// as this will cause a rolling update of the Pods, typically these are fields where
	// the Operator sets defaults, and we changed the default behaviour
	in.BlankContainerFields(deployment, &desiredPodSpec)
	in.BlankContainerFields(deployment, &currentPodSpec)
	in.BlankContainerFields(deployment, &originalPodSpec)

	// Sort the environment variables, so we do not patch on just a re-ordering of env vars
	in.SortEnvForAllContainers(&desiredPodSpec)
	in.SortEnvForAllContainers(&currentPodSpec)
	in.SortEnvForAllContainers(&originalPodSpec)

	// ensure the Coherence image is present so that we do not patch on a Coherence resource
	// from pre-3.1.x that does not have images set
	deploymentSpec, _ := deployment.GetStatefulSetSpec()
	if deploymentSpec.Image == nil {
		cohImage := in.GetCoherenceImage(&desiredPodSpec)
		in.SetCoherenceImage(&originalPodSpec, cohImage)
		in.SetCoherenceImage(&currentPodSpec, cohImage)
	}

	// a callback function that the 3-way patch method will call just before it applies a patch
	// if there is any patch to apply, this will check StatusHA if required and update the deployment status
	callback := func() {
		// ensure that the deployment has an "Upgrading" status
		if err := in.UpdateCoherenceStatusPhase(ctx, deployment.GetNamespacedName(), coh.ConditionTypeRollingUpgrade); err != nil {
			logger.Error(err, "Error updating deployment status to Upgrading")
		}
	}

	// fix the CreationTimestamp so that it is not in the patch
	desired.SetCreationTimestamp(current.GetCreationTimestamp())

	// create the patch to see whether there is anything to update
	patch, data, err := in.CreateThreeWayPatch(current.GetName(), original, desired, current, patching.PatchIgnore)
	if err != nil {
		return reconcile.Result{}, errors.Wrapf(err, "failed to create patch for StatefulSet/%s", current.GetName())
	}

	if patch == nil {
		// nothing to patch so just return
		return reconcile.Result{}, nil
	}

	if deploymentSpec.CheckHABeforeUpdate() {
		// Check we have the expected number of ready replicas
		if readyReplicas != currentReplicas {
			logger.Info("Re-queuing update request. StatefulSet Status not all replicas are ready", "Ready", readyReplicas, "CurrentReplicas", currentReplicas)
			return reconcile.Result{RequeueAfter: time.Minute}, nil
		}

		// perform the StatusHA check...
		checker := probe.CoherenceProbe{Client: in.GetClient(), Config: in.GetManager().GetConfig()}
		ha := checker.IsStatusHA(ctx, deployment, current)
		if !ha {
			logger.Info("Coherence cluster is not StatusHA - re-queuing update request.")
			return reconcile.Result{RequeueAfter: time.Minute}, nil
		}
	} else {
		// the user specifically set a forced update!
		logger.V(0).Info("WARNING - Updating StatefulSet without a StatusHA test, update was forced")
	}

	// now apply the patch
	patched, err := in.ApplyThreeWayPatchWithCallback(ctx, current.GetName(), current, patch, data, callback)

	// log the result of patching
	switch {
	case err != nil:
		logger.Info("Error patching StatefulSet " + err.Error())
		return in.HandleErrAndRequeue(ctx, err, deployment, fmt.Sprintf(FailedToPatchMessage, deployment.GetName(), err.Error()), logger)
	case !patched:
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}

	return reconcile.Result{}, nil
}

// suspendServices suspends Coherence services in the target deployment.
func (in *ReconcileStatefulSet) suspendServices(ctx context.Context, deployment coh.CoherenceResource, current *appsv1.StatefulSet) (probe.ServiceSuspendStatus, error) {
	p := probe.CoherenceProbe{
		Client:        in.GetClient(),
		Config:        in.GetManager().GetConfig(),
		EventRecorder: events.NewOwnedEventRecorder(deployment, in.GetEventRecorder()),
	}
	return p.SuspendServicesWithError(ctx, deployment, current)
}

// Scale will scale a StatefulSet up or down
func (in *ReconcileStatefulSet) scale(ctx context.Context, deployment coh.CoherenceResource, sts *appsv1.StatefulSet, current, desired int32) (reconcile.Result, error) {
	// if the StatefulSet is not stable we cannot scale (e.g. it might already be in the middle of a rolling upgrade)
	logger := in.GetLog().WithValues("Namespace", deployment.GetNamespace(), "Name", deployment.GetName())
	logger.Info("Scaling StatefulSet", "Current", current, "Desired", desired)

	spec, _ := deployment.GetStatefulSetSpec()
	policy := spec.GetEffectiveScalingPolicy()

	// ensure that the deployment has a Scaling status
	if err := in.UpdateCoherenceStatusPhase(ctx, deployment.GetNamespacedName(), coh.ConditionTypeScaling); err != nil {
		logger.Error(err, "Error updating deployment status to Scaling")
	}

	switch policy {
	case coh.SafeScaling:
		return in.safeScale(ctx, deployment, sts, desired, current)
	case coh.ParallelScaling:
		return in.parallelScale(ctx, deployment, sts, desired)
	case coh.ParallelUpSafeDownScaling:
		if desired > current {
			return in.parallelScale(ctx, deployment, sts, desired)
		}
		return in.safeScale(ctx, deployment, sts, desired, current)
	default:
		// shouldn't get here, but better safe than sorry
		return in.safeScale(ctx, deployment, sts, desired, current)
	}
}

// A nil safe method to get the number of replicas for a StatefulSet
func (in *ReconcileStatefulSet) getReplicas(sts *appsv1.StatefulSet) int32 {
	if sts == nil || sts.Spec.Replicas == nil {
		return 1
	}
	return *sts.Spec.Replicas
}

// safeScale will scale a StatefulSet up or down by one and requeue the request.
func (in *ReconcileStatefulSet) safeScale(ctx context.Context, deployment coh.CoherenceResource, sts *appsv1.StatefulSet, desired int32, current int32) (reconcile.Result, error) {
	logger := in.GetLog().WithValues("Namespace", deployment.GetNamespace(), "Name", deployment.GetName())
	logger.Info("Safe scaling StatefulSet", "Current", current, "Desired", desired)

	if sts.Status.ReadyReplicas != current {
		logger.Info("Coherence cluster is not StatusHA - Re-queuing scaling request. Stateful set not ready", "Ready", sts.Status.ReadyReplicas, "Replicas", current)
	}

	checker := probe.CoherenceProbe{Client: in.GetClient(), Config: in.GetManager().GetConfig()}
	ha := current == 1 || checker.IsStatusHA(ctx, deployment, sts)

	if ha {
		var replicas int32

		if desired > current {
			replicas = current + 1
		} else {
			replicas = current - 1
		}

		logger.Info("Coherence cluster is StatusHA, safely scaling", "Current", current, "Replicas", replicas, "Desired", desired)

		// use the parallel method to just scale by one
		_, err := in.parallelScale(ctx, deployment, sts, replicas)
		if err == nil {
			if replicas == desired {
				// we're at the desired size so finished scaling
				return reconcile.Result{}, nil
			}
			// scaled by one but not yet at the desired size - requeue request after one minute
			return reconcile.Result{RequeueAfter: time.Minute}, nil
		}
		// failed
		return in.HandleErrAndRequeue(ctx, err, deployment, fmt.Sprintf(FailedToScaleMessage, deployment.GetName(), current, replicas, err.Error()), logger)
	}

	// Not StatusHA - wait at least one minute
	retryIn := in.statusHARetry
	if retryIn < time.Minute {
		retryIn = time.Minute
	}
	logger.Info("Coherence cluster is not StatusHA - Re-queuing scaling request", "Retry", retryIn)
	return reconcile.Result{RequeueAfter: retryIn}, nil
}

// parallelScale will scale the StatefulSet by the required amount in one request.
func (in *ReconcileStatefulSet) parallelScale(ctx context.Context, deployment coh.CoherenceResource, sts *appsv1.StatefulSet, replicas int32) (reconcile.Result, error) {
	logger := in.GetLog().WithValues("Namespace", deployment.GetNamespace(), "Name", deployment.GetName())
	logger.Info("Scaling StatefulSet", "Replicas", replicas)

	evts := in.GetEventRecorder()

	// Update this Coherence resource's status
	status := deployment.GetStatus()
	status.Phase = coh.ConditionTypeScaling
	status.Replicas = replicas

	if err := in.UpdateCoherenceStatusPhase(ctx, deployment.GetNamespacedName(), coh.ConditionTypeScaling); err != nil {
		logger.Error(err, "Error updating deployment status to Scaling")
	}

	// Create the desired state
	stsDesired := &appsv1.StatefulSet{}
	sts.DeepCopyInto(stsDesired)

	// we need to requeue if scaling down in case we need to then do a patch/upgrade
	var currentReplicas int32
	if stsDesired.Spec.Replicas != nil {
		currentReplicas = *stsDesired.Spec.Replicas
	} else {
		currentReplicas = 1
	}
	scaleDown := currentReplicas > replicas

	if stsDesired.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType {
		// The StatefulSet is using RollingUpdate as its update strategy.
		// We do not want any scaling to trigger an update of the existing cluster members so
		// we set the rolling update partition to be the replica count.
		// K8s will then scale up with the existing settings.
		// Once scaling has finished the rolling upgrade of the cluster will take place.
		if stsDesired.Spec.UpdateStrategy.RollingUpdate == nil {
			stsDesired.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
		}
		if scaleDown {
			// set the partition to the target replica count
			stsDesired.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(replicas)
		} else {
			stsDesired.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(currentReplicas)
		}
	}

	stsDesired.Spec.Replicas = &replicas

	// ThreeWayPatch theStatefulSet to trigger it to scale
	_, err := in.ThreeWayPatch(ctx, sts.Name, sts, sts, stsDesired)
	if err != nil {
		// send a failed scale event
		msg := fmt.Sprintf("failed to scale StatefulSet %s from %d to %d", sts.Name, in.getReplicas(sts), replicas)
		evts.Eventf(deployment, nil, corev1.EventTypeNormal, EventReasonScale, "ScaleStatefulSet", msg)
		return reconcile.Result{}, errors.Wrap(err, msg)
	}

	// send a successful scale event
	msg := fmt.Sprintf("scaled StatefulSet %s from %d to %d", sts.Name, in.getReplicas(sts), replicas)
	evts.Eventf(deployment, nil, corev1.EventTypeNormal, EventReasonScale, "ScaleStatefulSet", msg)

	if scaleDown {
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}
	return reconcile.Result{}, nil
}

// updateDeploymentStatus updates the Coherence resource's status.
func (in *ReconcileStatefulSet) updateDeploymentStatus(ctx context.Context, request reconcile.Request) (*coh.Coherence, error) {
	var err error
	var sts *appsv1.StatefulSet
	sts, _, err = in.MaybeFindStatefulSet(ctx, request.Namespace, request.Name)
	if err != nil {
		// an error occurred
		err = errors.Wrapf(err, "getting StatefulSet %s", request.Name)
		return nil, err
	}

	deployment := &coh.Coherence{}
	err = in.GetClient().Get(ctx, request.NamespacedName, deployment)
	switch {
	case err != nil && apierrors.IsNotFound(err):
		// deployment not found - possibly deleted
		err = nil
	case err != nil:
		// an error occurred
		err = errors.Wrapf(err, "getting deployment %s", request.Name)
	case deployment.GetDeletionTimestamp() != nil:
		// deployment is being deleted
		err = nil
	default:
		updated := deployment.DeepCopy()
		var stsStatus *appsv1.StatefulSetStatus
		if sts == nil {
			stsStatus = nil
		} else {
			stsStatus = &sts.Status
		}
		if updated.Status.Update(deployment, stsStatus) {
			err = in.GetClient().Status().Update(ctx, updated)
		}
	}
	return deployment, err
}

// parseStatusHaRetry parses the STATUS_HA_RETRY value, rejecting zero and
// negative durations so the caller falls back to the default.
func parseStatusHaRetry(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration must be greater than zero")
	}
	return d, nil
}
