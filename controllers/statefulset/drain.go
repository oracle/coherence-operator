/*
 * Copyright (c) 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * https://oss.oracle.com/licenses/upl.
 */
package statefulset

import (
	"context"
	"crypto/sha256"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	coh "github.com/oracle/coherence-operator/api/v1"
	"github.com/oracle/coherence-operator/pkg/events"
	"github.com/oracle/coherence-operator/pkg/probe"
	appsv1 "k8s.io/api/apps/v1"
	coordination "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	recorder "k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	preparing        = "Preparing"
	draining         = "Draining"
	committing       = "Committing"
	cancelling       = "Cancelling"
	awaitingRemoval  = "AwaitingRemoval"
	recovering       = "Recovering"
	releasing        = "Releasing"
	resumeAnnotation = "coherence.oracle.com/resume-drain"
	stepAnnotation   = "coherence.oracle.com/drain-step"
)

type removal struct {
	client.Client
	reader   client.Reader
	recorder recorder.EventRecorder
	probe    *probe.CoherenceProbe
	c        *coh.Coherence
	sts      *appsv1.StatefulSet
	original *coh.Coherence
}

// ReconcileDrain runs before finalization, secondary-resource teardown and
// StatefulSet scaling. Both controllers can receive events for the same step.
func ReconcileDrain(ctx context.Context, mgr manager.Manager, cached *coh.Coherence) (bool, reconcile.Result, error) {
	if cached.Drain() == nil && cached.Status.Drain == nil {
		return false, reconcile.Result{}, nil
	}
	r := &removal{Client: mgr.GetClient(), reader: mgr.GetAPIReader(), recorder: mgr.GetEventRecorder(controllerName)}
	r.probe = &probe.CoherenceProbe{Client: r.Client, Config: mgr.GetConfig(), EventRecorder: events.NewOwnedEventRecorder(cached, r.recorder)}
	return r.reconcile(ctx, cached)
}

func (r *removal) reconcile(ctx context.Context, cached *coh.Coherence) (bool, reconcile.Result, error) {
	key := client.ObjectKeyFromObject(cached)
	r.sts = &appsv1.StatefulSet{}
	// Read the fence before the plan. A stale worker must never combine an old
	// plan with a new StatefulSet resourceVersion after a cancellation.
	err := r.reader.Get(ctx, key, r.sts)
	if err != nil && !apierrors.IsNotFound(err) {
		return true, reconcile.Result{}, err
	}
	exists := err == nil
	r.c = &coh.Coherence{}
	if err = r.reader.Get(ctx, key, r.c); err != nil {
		return true, reconcile.Result{}, client.IgnoreNotFound(err)
	}
	c, s := r.c, r.sts
	retry := reconcile.Result{RequeueAfter: 3 * time.Second}
	if c.UID != cached.UID || c.Generation != cached.Generation {
		return true, retry, nil
	}
	if c.Status.Drain == nil && (c.Drain() == nil || c.DeletionTimestamp != nil || !exists || replicas(s) <= c.GetReplicas()) {
		// Defer disruptive changes in a sibling role until recovery. Allow new
		// capacity to join a cluster whose evacuation is blocked on topology.
		if c.Drain() != nil && exists && replicas(s) >= c.GetReplicas() {
			l := &coordination.Lease{}
			err := r.reader.Get(ctx, leaseKey(c.Namespace, c.GetCoherenceClusterName()), l)
			if err == nil {
				// The plan may have changed since the first read, even for this role.
				_, err = r.validateLeaseOwner(ctx, l)
				return true, retry, err
			}
			if err != nil && !apierrors.IsNotFound(err) {
				return true, reconcile.Result{}, err
			}
		}
		return cached.Status.Drain != nil, retry, nil
	}
	if !exists || !metav1.IsControlledBy(s, c) || s.DeletionTimestamp != nil {
		return true, retry, fmt.Errorf("drain requires the original, live StatefulSet")
	}
	r.original = c.DeepCopy()
	c.Status.SetCondition(r.original, coh.Condition{Type: coh.ConditionTypeScaling})
	c.Status.ObservedReplicas = s.Status.Replicas
	c.Status.CurrentReplicas = s.Status.CurrentReplicas
	c.Status.ReadyReplicas = s.Status.ReadyReplicas
	reason, message, err := r.advance(ctx)
	if err != nil {
		return true, reconcile.Result{}, err
	}
	condition := coh.Condition{Type: coh.ConditionTypeScaleInBlocked, Status: corev1.ConditionFalse, Reason: coh.ConditionReason(reason), Message: message}
	kind := corev1.EventTypeNormal
	if message != "" {
		condition.Status = corev1.ConditionTrue
		kind = corev1.EventTypeWarning
		retry.RequeueAfter = 10 * time.Second
	}
	changed := c.Status.Conditions.SetCondition(condition)
	if !reflect.DeepEqual(r.original.Status, c.Status) {
		if err := r.Status().Update(ctx, c); err != nil {
			return true, reconcile.Result{}, err
		}
		if changed && r.recorder != nil {
			if message == "" {
				message = "Member removal: " + reason
			}
			r.recorder.Eventf(c, nil, kind, reason, "ScaleIn", "%s", message)
		}
	}
	return true, retry, nil
}

func replicas(s *appsv1.StatefulSet) int32 { return ptr.Deref(s.Spec.Replicas, int32(1)) }

func lastPod(s *appsv1.StatefulSet) string {
	var start int32
	if s.Spec.Ordinals != nil {
		start = s.Spec.Ordinals.Start
	}
	return fmt.Sprintf("%s-%d", s.Name, start+replicas(s)-1)
}

func container(p *corev1.Pod) *corev1.ContainerStatus {
	for i := range p.Status.ContainerStatuses {
		v := &p.Status.ContainerStatuses[i]
		if v.Name == coh.ContainerNameCoherence && v.ContainerID != "" && v.State.Running != nil {
			return v
		}
	}
	return nil
}

func (r *removal) healthy(ctx context.Context, skip string) bool {
	s := r.sts
	if s.Status.ObservedGeneration < s.Generation || s.Status.Replicas != replicas(s) {
		return false
	}
	pods := &corev1.PodList{}
	if err := r.reader.List(ctx, pods, client.InNamespace(s.Namespace), client.MatchingLabels(s.Spec.Selector.MatchLabels)); err != nil || len(pods.Items) != int(replicas(s)) {
		return false
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if !metav1.IsControlledBy(p, s) || p.DeletionTimestamp != nil {
			return false
		}
		if p.Name != skip {
			if ready, _ := r.probe.IsPodReady(*p); !ready {
				return false
			}
		}
	}
	if skip != "" {
		return true
	}
	if s.Status.ReadyReplicas != replicas(s) {
		return false
	}
	if replicas(s) > 0 {
		return r.probe.IsStatusHA(ctx, r.c, s)
	}
	// When removing a role's final member, check the other managed roles.
	roles := &coh.CoherenceList{}
	if err := r.reader.List(ctx, roles, client.InNamespace(s.Namespace)); err != nil {
		return false
	}
	for i := range roles.Items {
		role := &roles.Items[i]
		if role.UID == r.c.UID || role.GetCoherenceClusterName() != r.c.Status.Drain.Cluster {
			continue
		}
		other := &appsv1.StatefulSet{}
		err := r.reader.Get(ctx, client.ObjectKeyFromObject(role), other)
		if apierrors.IsNotFound(err) && role.GetReplicas() == 0 {
			continue
		}
		if err != nil || !metav1.IsControlledBy(other, role) || other.DeletionTimestamp != nil ||
			other.Status.ObservedGeneration < other.Generation || other.Status.Replicas != replicas(other) ||
			other.Status.ReadyReplicas != replicas(other) || replicas(other) > 0 && !r.probe.IsStatusHA(ctx, role, other) {
			return false
		}
	}
	return true
}

// A Lease belongs to the durable request, not a controller process. There is
// deliberately no timeout-based takeover while a committed deletion can be pending.
func leaseKey(ns, cluster string) client.ObjectKey {
	return client.ObjectKey{Namespace: ns, Name: fmt.Sprintf("coherence-drain-%x", sha256.Sum256([]byte(cluster)))[:63]}
}

func (r *removal) lease(ctx context.Context, d *coh.DrainStatus) (bool, error) {
	k := leaseKey(r.c.Namespace, d.Cluster)
	l := &coordination.Lease{}
	err := r.reader.Get(ctx, k, l)
	if apierrors.IsNotFound(err) {
		if d.Phase == releasing {
			return true, nil
		}
		if d.Phase != preparing {
			return false, nil
		}
		l.Name, l.Namespace = k.Name, k.Namespace
		l.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(r.c, coh.GroupVersion.WithKind("Coherence"))}
		l.Spec.HolderIdentity = ptr.To(d.RequestID)
		if err = r.Create(ctx, l); err != nil {
			return false, err
		}
		return r.validateLeaseOwner(ctx, l)
	}
	if err != nil {
		return false, err
	}
	if ptr.Deref(l.Spec.HolderIdentity, "") != d.RequestID || !metav1.IsControlledBy(l, r.c) {
		if d.Phase == releasing {
			return true, nil
		}
		_, err = r.validateLeaseOwner(ctx, l)
		return false, err
	}
	if d.Phase == releasing {
		err = r.Delete(ctx, l, client.Preconditions{UID: &l.UID, ResourceVersion: &l.ResourceVersion})
		return true, client.IgnoreNotFound(err)
	}
	return l.DeletionTimestamp == nil, nil
}

// validateLeaseOwner checks the durable request after reading or creating its
// Lease. A late Create can race with withdrawal, and its caller may never see
// the response. A waiter can clean up only after a live read of the same owner
// proves that the request has ended. Never take over based on elapsed time.
func (r *removal) validateLeaseOwner(ctx context.Context, l *coordination.Lease) (bool, error) {
	owner := metav1.GetControllerOf(l)
	holder := ptr.Deref(l.Spec.HolderIdentity, "")
	if owner == nil || owner.Kind != "Coherence" || owner.APIVersion != coh.GroupVersion.String() || holder == "" {
		return false, nil
	}
	current := &coh.Coherence{}
	if err := r.reader.Get(ctx, client.ObjectKey{Namespace: l.Namespace, Name: owner.Name}, current); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if current.UID != owner.UID {
		// Kubernetes collects Leases whose owner no longer exists.
		return false, nil
	}
	if active := current.Status.Drain; active != nil && active.RequestID == holder {
		return true, nil
	}
	return false, client.IgnoreNotFound(r.Delete(ctx, l, client.Preconditions{UID: &l.UID, ResourceVersion: &l.ResourceVersion}))
}

func (r *removal) prepare(ctx context.Context) (string, string, error) {
	c, s := r.c, r.sts
	timeout, err := c.DrainTimeout()
	if err != nil {
		return "InvalidDrainPolicy", err.Error(), nil
	}
	if s.Status.CurrentRevision != s.Status.UpdateRevision || !r.healthy(ctx, "") {
		return "WaitingForHealth", "waiting for stable, healthy members", nil
	}
	pod := &corev1.Pod{}
	if err := r.reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: lastPod(s)}, pod); err != nil {
		return "", "", err
	}
	v := container(pod)
	if v == nil || !metav1.IsControlledBy(pod, s) || pod.DeletionTimestamp != nil {
		return "WaitingForPod", "waiting for the target Coherence container", nil
	}
	c.Status.Drain = &coh.DrainStatus{
		Phase: preparing, Cluster: c.GetCoherenceClusterName(), Generation: c.Generation,
		StatefulSetUID: s.UID, From: replicas(s), Pod: pod.Name, PodUID: pod.UID,
		ContainerID: v.ContainerID, RestartCount: v.RestartCount,
		RequestID: uuid.NewString(), TimeoutMillis: timeout.Milliseconds(),
		Connection: *c.Drain().DeepCopy(), Port: c.Spec.Coherence.GetManagementPort(),
	}
	return preparing, "", nil
}

func (r *removal) wanted(d *coh.DrainStatus) bool {
	c := r.c
	policy := c.Spec.GetEffectiveScalingPolicy()
	return c.DeletionTimestamp == nil && c.Drain() != nil && c.GetReplicas() < d.From &&
		c.GetCoherenceClusterName() == d.Cluster && (policy == coh.SafeScaling || policy == coh.ParallelUpSafeDownScaling)
}

func (r *removal) advance(ctx context.Context) (string, string, error) {
	c, s := r.c, r.sts
	d := c.Status.Drain
	if d == nil {
		return r.prepare(ctx)
	}
	if s.UID != d.StatefulSetUID {
		return "TargetChanged", "StatefulSet identity changed during removal", nil
	}
	if d.Phase == preparing && !r.wanted(d) {
		d.Phase = releasing
	}
	held, err := r.lease(ctx, d)
	if err != nil {
		return "", "", err
	}
	if !held {
		return "WaitingForLease", "waiting for the cluster removal lease", nil
	}
	if d.Phase == releasing {
		c.Status.Drain = nil
		return "DrainComplete", "", nil
	}
	marker := s.Annotations[stepAnnotation]
	if marker == d.RequestID {
		if replicas(s) != d.From-1 {
			return "ScaleConflict", "committed replica count changed unexpectedly", nil
		}
		if d.Phase != recovering {
			d.Phase = awaitingRemoval
		}
	} else if replicas(s) != d.From || lastPod(s) != d.Pod || d.Phase == awaitingRemoval {
		return "ScaleConflict", "replica count, target ordinal or removal marker changed", nil
	}
	pod := &corev1.Pod{}
	err = r.reader.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: d.Pod}, pod)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", "", err
	}
	gone := apierrors.IsNotFound(err) || pod.UID != d.PodUID
	if d.Phase == awaitingRemoval {
		if !gone {
			return awaitingRemoval, "", nil
		}
		d.Phase = recovering
	}
	if d.Phase == recovering {
		if !r.healthy(ctx, "") {
			return recovering, "waiting for surviving members to recover", nil
		}
		d.Phase = releasing
		return releasing, "", nil
	}
	if marker == "cancel:"+d.RequestID {
		d.Phase = cancelling
	}
	if !r.wanted(d) && d.Phase != cancelling {
		// A conditional write on the same object invalidates any outstanding commit.
		if err := r.mark(ctx, d, false); err != nil {
			return "", "", err
		}
		d.Phase = cancelling
		return cancelling, "", nil
	}
	v := container(pod)
	if gone || v != nil && (v.ContainerID != d.ContainerID || v.RestartCount != d.RestartCount) {
		d.Phase = recovering
		return "TargetChanged", "target incarnation left before commitment", nil
	}
	if v == nil || pod.DeletionTimestamp != nil || !metav1.IsControlledBy(pod, s) {
		return "WaitingForPod", "waiting for the original target or confirmed departure", nil
	}
	if d.Phase == cancelling && d.TargetUID == "" {
		d.Phase = releasing
		return releasing, "", nil
	}
	remote, err := r.probe.NewMemberDrain(ctx, pod, d)
	if err != nil {
		return "ManagementUnavailable", err.Error(), nil
	}
	info, err := remote.Discover(ctx, d.Cluster)
	if err != nil {
		return "DiscoveryFailed", err.Error(), nil
	}
	if d.Phase == preparing {
		if s.Status.CurrentRevision != s.Status.UpdateRevision || !r.healthy(ctx, "") {
			return "WaitingForHealth", "waiting for stable, healthy members after lease acquisition", nil
		}
		if info.ID != "" || info.Draining {
			return "DrainConflict", "the target already has an administrative drain", nil
		}
		d.TargetUID = info.TargetUID
		d.Phase = draining
		return draining, "", nil
	}
	if info.TargetUID != d.TargetUID {
		d.Phase = recovering
		return "TargetChanged", "Coherence member incarnation changed", nil
	}
	op, err := remote.Observe(ctx, d)
	if err != nil {
		return "DrainUnavailable", err.Error(), nil
	}
	d.OperationID, d.Attempt, d.State, d.Services = op.ID, op.Attempt, op.State, op.Services
	if op.Rejected {
		if !r.wanted(d) || len(op.Blockers) > 0 && strings.HasPrefix(op.Blockers[0], "CONFLICT:") {
			d.Phase = releasing
		}
		return "AdmissionRejected", diagnostic(op), nil
	}
	if op.State == "CANCELLED" || op.State == "TARGET_LEFT" {
		d.Phase = recovering
		return recovering, "", nil
	}
	if d.Phase == cancelling {
		if op.CanCancel {
			if _, err := remote.Cancel(ctx, d); err != nil {
				return "CancelFailed", err.Error(), nil
			}
		}
		return cancelling, "", nil
	}
	if op.CanResume && (op.State == "TIMED_OUT" || op.State == "FAILED") &&
		c.Annotations[resumeAnnotation] == fmt.Sprintf("%s/%d", op.ID, op.Attempt) {
		// Consume a single operator instruction with optimistic concurrency before
		// issuing a non-idempotent resume. A lost reply is resolved by polling.
		claim := r.original.DeepCopy()
		delete(claim.Annotations, resumeAnnotation)
		if err := r.Patch(ctx, claim, client.MergeFromWithOptions(r.original, client.MergeFromWithOptimisticLock{})); err != nil {
			return "", "", err
		}
		c.ResourceVersion = claim.ResourceVersion
		next, err := remote.Resume(ctx, d)
		if err != nil {
			return "ResumeUncertain", err.Error(), nil
		}
		d.Attempt, d.State, d.Services = next.Attempt, next.State, next.Services
		d.Phase = draining
		return "ResumeRequested", "", nil
	}
	if op.State != "DRAINED" || !op.ReadyToStop {
		d.Phase = draining
		if op.State == "PENDING" || op.State == "DRAINING" {
			return draining, "", nil
		}
		return "DrainBlocked", diagnostic(op), nil
	}
	if d.Phase != committing {
		d.Phase = committing
		return committing, "", nil
	}
	if info.ID != d.OperationID || !info.Draining || !r.healthy(ctx, d.Pod) {
		return "Revalidating", "waiting for current drain and healthy survivors", nil
	}
	if err := r.mark(ctx, d, true); err != nil {
		return "", "", err
	}
	d.Phase = awaitingRemoval
	return awaitingRemoval, "", nil
}

func diagnostic(op probe.DrainOperation) string {
	msg := op.State + " " + strings.Join(op.Blockers, ", ")
	if op.CanResume {
		msg += " (resume available)"
	}
	if len(msg) > 800 {
		msg = msg[:800]
	}
	return msg
}

// The StatefulSet is the serialization point for reversal and commit. Update
// includes its UID and resourceVersion, and the marker survives a lost reply.
func (r *removal) mark(ctx context.Context, d *coh.DrainStatus, commit bool) error {
	s := r.sts
	if s.Annotations == nil {
		s.Annotations = make(map[string]string)
	}
	s.Annotations[stepAnnotation] = "cancel:" + d.RequestID
	if commit {
		p := &corev1.Pod{}
		if err := r.reader.Get(ctx, client.ObjectKey{Namespace: r.c.Namespace, Name: d.Pod}, p); err != nil {
			return err
		}
		v := container(p)
		if p.UID != d.PodUID || p.DeletionTimestamp != nil || v == nil || v.ContainerID != d.ContainerID || v.RestartCount != d.RestartCount || !metav1.IsControlledBy(p, s) {
			return fmt.Errorf("drain target changed before commit")
		}
		s.Annotations[stepAnnotation] = d.RequestID
		s.Spec.Replicas = ptr.To(d.From - 1)
		if s.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType {
			if s.Spec.UpdateStrategy.RollingUpdate == nil {
				s.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{}
			}
			s.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To(d.From - 1)
		}
	}
	latest := &coh.Coherence{}
	if err := r.reader.Get(ctx, client.ObjectKeyFromObject(r.c), latest); err != nil {
		return err
	}
	if latest.UID != r.c.UID || latest.ResourceVersion != r.c.ResourceVersion {
		return fmt.Errorf("drain plan changed during reconciliation")
	}
	return r.Update(ctx, s)
}
