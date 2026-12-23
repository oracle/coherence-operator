/*
 * Copyright (c) 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * https://oss.oracle.com/licenses/upl.
 */
package statefulset

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	coh "github.com/oracle/coherence-operator/api/v1"
	"github.com/oracle/coherence-operator/pkg/probe"
	appsv1 "k8s.io/api/apps/v1"
	coordination "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type drainFixture struct {
	t      *testing.T
	ctx    context.Context
	kube   client.Client
	key    client.ObjectKey
	podKey client.ObjectKey
	server *httptest.Server
	sync.Mutex
	info          probe.DrainInfo
	op            probe.DrainOperation
	requests      []string
	resumes       int
	cancels       int
	reject        int
	drop          bool
	identityFault string
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *drainFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	if u, p, ok := r.BasicAuth(); !ok || u != "operator" || p != "password" {
		f.t.Error("missing credentials")
		w.WriteHeader(401)
		return
	}
	if f.reject != 0 {
		http.Error(w, "secret response", f.reject)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	const root = "/management/coherence/cluster"
	const path = root + "/members/42/drain"
	switch r.Method + " " + r.URL.Path {
	case "GET " + root:
		// A remote management senior must never become the removal target.
		fmt.Fprint(w, `{"clusterName":"shared","localMemberId":1}`)
		return
	case "GET " + root + "/members", "GET " + root + "/members/42":
		target := map[string]string{"memberName": f.podKey.Name, "nodeId": "42", "unicastAddress": "wka/127.0.0.1", "UID": "node"}
		if r.URL.Path == root+"/members" {
			members := []map[string]string{{"memberName": "senior", "nodeId": "1", "unicastAddress": "/127.0.0.2", "UID": "senior"}, target}
			switch f.identityFault {
			case "name":
				target["memberName"] = "unrelated"
			case "ip":
				target["unicastAddress"] = "/127.0.0.2"
			case "duplicate":
				members = append(members, target)
			case "missing":
				members = members[:1]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": members})
		} else {
			if f.identityFault == "reused" {
				target["UID"] = "replacement"
			}
			_ = json.NewEncoder(w).Encode(target)
		}
		return
	case "GET " + path:
		_ = json.NewEncoder(w).Encode(f.info)
		return
	case "POST " + path:
		var req struct {
			RequestID, ExpectedTargetUID string
			TimeoutMillis                int64
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.ExpectedTargetUID != "0xABC" || req.TimeoutMillis != 300000 || req.RequestID == "" {
			f.t.Error("incorrect admission", req)
		}
		f.requests = append(f.requests, req.RequestID)
		f.info.ID = f.op.ID
		f.info.Draining = true
		w.Header().Set("Location", "https://wrong.invalid/untrusted")
		w.WriteHeader(http.StatusAccepted)
		if f.drop {
			f.drop = false
			return
		}
	case "GET " + path + "/" + f.op.ID:
	case "POST " + path + "/" + f.op.ID + "/resume":
		f.resumes++
		f.op.State = "PENDING"
		f.op.Attempt++
		f.op.CanResume = false
		w.WriteHeader(http.StatusAccepted)
	case "POST " + path + "/" + f.op.ID + "/cancel":
		f.cancels++
		f.op.State = "CANCELLING"
		f.op.CanCancel = false
		w.WriteHeader(http.StatusAccepted)
	default:
		f.t.Errorf("unexpected drain request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(404)
		return
	}
	_ = json.NewEncoder(w).Encode(f.op)
}

func newDrain(t *testing.T, n int32) *drainFixture {
	t.Helper()
	f := &drainFixture{
		t: t, ctx: t.Context(), key: client.ObjectKey{Namespace: "test", Name: "storage"},
		info: probe.DrainInfo{ProtocolVersion: 1, TargetUID: "0xABC"},
		op:   probe.DrainOperation{ID: uuid.NewString(), TargetUID: "0xABC", Attempt: 1, State: "DRAINING", CanCancel: true},
	}
	f.server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	ref := func(k string) corev1.SecretKeySelector {
		return corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "management"}, Key: k}
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "management"},
		Data: map[string][]byte{
			"user": []byte("operator"), "password": []byte("password"),
			"ca": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw}),
		},
	}
	c := &coh.Coherence{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "storage", UID: "resource", Generation: 3}}
	c.Spec.Cluster = ptr.To("shared")
	c.SetReplicas(n - 1)
	c.Spec.Coherence = &coh.CoherenceSpec{Management: &coh.PortSpecWithSSL{Port: ptr.To(int32(f.server.Listener.Addr().(*net.TCPAddr).Port))}}
	c.Spec.Scaling = &coh.ScalingSpec{
		Probe: &coh.Probe{},
		Drain: &coh.DrainSpec{
			BasicAuth: coh.HTTPBasicAuth{Username: ref("user"), Password: ref("password")},
			TLS:       coh.HTTPClientTLS{CASecret: ref("ca"), ServerName: "example.com"},
		},
	}
	labels := map[string]string{"role": "storage"}
	s := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "storage", Namespace: "test", UID: "set",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, coh.GroupVersion.WithKind("Coherence"))},
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &n, Ordinals: &appsv1.StatefulSetOrdinals{Start: 5},
			Selector:       &metav1.LabelSelector{MatchLabels: labels},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType},
		},
		Status: appsv1.StatefulSetStatus{ReadyReplicas: n, Replicas: n, CurrentReplicas: n},
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, coh.AddToScheme, coordination.AddToScheme} {
		check(t, add(scheme))
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(c, s, &corev1.Pod{}).WithObjects(c, s, secret)
	for i := range n {
		name := fmt.Sprintf("storage-%d", i+5)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "test", UID: types.UID(name), Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
			},
			Status: corev1.PodStatus{
				PodIP: "127.0.0.1", Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: coh.ContainerNameCoherence, ContainerID: "container-" + name,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			},
		}
		b.WithObjects(pod)
		f.podKey = client.ObjectKeyFromObject(pod)
	}
	f.kube = b.Build()
	return f
}

func (f *drainFixture) cr() *coh.Coherence {
	c := &coh.Coherence{}
	check(f.t, f.kube.Get(f.ctx, f.key, c))
	return c
}

func (f *drainFixture) sts() *appsv1.StatefulSet {
	s := &appsv1.StatefulSet{}
	check(f.t, f.kube.Get(f.ctx, f.key, s))
	return s
}

func (f *drainFixture) pod() *corev1.Pod {
	p := &corev1.Pod{}
	check(f.t, f.kube.Get(f.ctx, f.podKey, p))
	return p
}

func (f *drainFixture) scale(n int32) {
	c := f.cr()
	c.SetReplicas(n)
	c.Generation++
	check(f.t, f.kube.Update(f.ctx, c))
}

func (f *drainFixture) run(k client.Client) error {
	// Every pass starts with a fresh reconciler to exercise crash recovery.
	r := &removal{Client: k, reader: f.kube, probe: &probe.CoherenceProbe{Client: k}}
	handled, res, err := r.reconcile(f.ctx, f.cr())
	if err == nil && (!handled || res.RequeueAfter <= 0) {
		f.t.Fatal("missing periodic reconciliation")
	}
	return err
}

func (f *drainFixture) step(phase string) {
	f.t.Helper()
	check(f.t, f.run(f.kube))
	c := f.cr()
	if phase == "" && c.Status.Drain == nil {
		return
	}
	if c.Status.Drain == nil || c.Status.Drain.Phase != phase {
		f.t.Fatalf("wanted %s; got %+v, conditions %v", phase, c.Status.Drain, c.Status.Conditions)
	}
}

func (f *drainFixture) start() {
	f.t.Helper()
	f.step(preparing)
	f.step(draining)
	f.step(draining)
}

func (f *drainFixture) certify() {
	f.Lock()
	f.op.State = "DRAINED"
	f.op.ReadyToStop = true
	f.Unlock()
	f.step(committing)
}

func (f *drainFixture) complete() {
	check(f.t, f.kube.Delete(f.ctx, f.pod()))
	f.step(recovering)
	s := f.sts()
	s.Status.Replicas = replicas(s)
	s.Status.ReadyReplicas = replicas(s)
	s.Status.CurrentReplicas = replicas(s)
	s.Status.ObservedGeneration = s.Generation
	check(f.t, f.kube.Status().Update(f.ctx, s))
	f.step(releasing)
	f.step("")
	if err := f.kube.Get(f.ctx, leaseKey("test", "shared"), &coordination.Lease{}); !apierrors.IsNotFound(err) {
		f.t.Fatal("lease retained after recovery", err)
	}
}

type lostReply struct{ client.Client }

func (l lostReply) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := l.Client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	return errors.New("reply lost")
}

func TestDrainCommitSurvivesLostRepliesAndReversal(t *testing.T) {
	f := newDrain(t, 3)
	f.drop = true
	f.scale(1)
	f.start()
	if f.cr().Status.Drain.OperationID != "" {
		t.Fatal("accepted an incomplete response")
	}
	p := f.pod()
	p.Status.Conditions[0].Status = corev1.ConditionFalse
	check(t, f.kube.Status().Update(f.ctx, p))
	f.step(draining)
	if len(f.requests) != 2 || f.requests[0] != f.requests[1] || f.cr().Status.Drain.Pod != "storage-7" {
		t.Fatal("admission retry or ordinal mismatch")
	}
	f.certify()
	if err := f.run(lostReply{f.kube}); err == nil {
		t.Fatal("expected lost acknowledgement")
	}
	f.scale(5)
	f.step(awaitingRemoval)
	f.step(awaitingRemoval)
	s := f.sts()
	if replicas(s) != 2 || s.Spec.UpdateStrategy.RollingUpdate == nil || *s.Spec.UpdateStrategy.RollingUpdate.Partition != 2 || f.cancels != 0 {
		t.Fatal("reversed or repeated committed removal")
	}
	f.complete()
}

func TestDrainCancellationFencesOutstandingWrite(t *testing.T) {
	f := newDrain(t, 3)
	f.start()
	f.certify()
	stale := f.sts()
	f.scale(3)
	f.step(cancelling)
	stale.Spec.Replicas = ptr.To(int32(2))
	if err := f.kube.Update(f.ctx, stale); !apierrors.IsConflict(err) {
		t.Fatal("stale decrement was not fenced", err)
	}
	f.step(cancelling)
	if f.cancels != 1 || replicas(f.sts()) != 3 {
		t.Fatal("expected one withdrawal and no decrement")
	}
	f.Lock()
	f.op.State = "CANCELLED"
	f.info.Draining = false
	f.Unlock()
	f.step(recovering)
	f.step(releasing)
	f.step("")
}

func TestDrainWaitsForCurrentReadiness(t *testing.T) {
	f := newDrain(t, 3)
	f.start()
	for _, state := range []string{"PENDING", "BLOCKED", "TIMED_OUT", "FAILED", "DRAINED"} {
		f.Lock()
		f.op.State = state
		f.op.CanResume = state == "TIMED_OUT" || state == "FAILED"
		f.op.Services = []coh.DrainProgress{{Service: "data", RemainingOwnership: 4}}
		f.Unlock()
		f.step(draining)
		c := f.cr()
		if c.Status.ObservedReplicas != 3 || c.Status.Replicas != 2 || replicas(f.sts()) != 3 || len(c.Status.Drain.Services) != 1 {
			t.Fatalf("incorrect blocked status %+v", c.Status)
		}
	}
	f.Lock()
	f.op.Attempt++
	f.Unlock()
	f.certify()
	f.Lock()
	f.op.ReadyToStop = false
	f.Unlock()
	f.step(draining)
	if replicas(f.sts()) != 3 {
		t.Fatal("stale success authorized deletion")
	}
}

func TestDrainRoleToZero(t *testing.T) {
	f := newDrain(t, 1)
	f.start()
	f.certify()
	f.step(awaitingRemoval)
	if replicas(f.sts()) != 0 || f.cr().Status.Phase == coh.ConditionTypeStopped {
		t.Fatal("premature stop or missing final decrement")
	}
	f.complete()
}

func TestDrainRejectsStaleIdentities(t *testing.T) {
	for _, kind := range []string{"pod", "container", "member", "operation", "attempt"} {
		t.Run(kind, func(t *testing.T) {
			f := newDrain(t, 2)
			f.start()
			f.certify()
			phase := recovering
			switch kind {
			case "pod":
				p := f.pod()
				check(t, f.kube.Delete(f.ctx, p))
				p.UID = "replacement"
				p.ResourceVersion = ""
				check(t, f.kube.Create(f.ctx, p))
			case "container":
				p := f.pod()
				p.Status.ContainerStatuses[0].RestartCount++
				check(t, f.kube.Status().Update(f.ctx, p))
			case "member":
				f.Lock()
				f.info.TargetUID = "new"
				f.Unlock()
			case "operation":
				f.Lock()
				f.op.TargetUID = "different"
				f.Unlock()
				phase = committing
			case "attempt":
				f.Lock()
				f.op.Attempt = 0
				f.Unlock()
				phase = committing
			}
			f.step(phase)
			if replicas(f.sts()) != 2 || f.cancels != 0 {
				t.Fatal("acted on stale identity")
			}
		})
	}
}

func TestDrainManagementFailures(t *testing.T) {
	for _, code := range []int{301, 401, 403, 404, 500, 0} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newDrain(t, 2)
			f.reject = code
			f.info.ProtocolVersion = 2
			f.step(preparing)
			f.step(preparing)
			cond := f.cr().Status.Conditions.GetCondition("ScaleInBlocked")
			if cond == nil || !cond.IsTrue() || strings.Contains(cond.Message, "secret response") || len(f.requests) != 0 || replicas(f.sts()) != 2 {
				t.Fatal("management failure must fail closed", cond)
			}
		})
	}
}

func TestDrainRejectedConflictRotatesToken(t *testing.T) {
	f := newDrain(t, 2)
	f.op.Rejected = true
	f.op.State = "FAILED"
	f.op.Blockers = []string{"CONFLICT: retained operation"}
	f.step(preparing)
	old := f.cr().Status.Drain.RequestID
	f.step(draining)
	f.step(releasing)
	f.step("")
	f.step(preparing)
	if f.cr().Status.Drain.RequestID == old || replicas(f.sts()) != 2 {
		t.Fatal("reused definitively rejected admission")
	}
}

func TestDrainLeaseHeldThroughRecovery(t *testing.T) {
	f := newDrain(t, 3)
	f.start()
	f.certify()
	other := f.cr()
	other.Name = "another-role"
	other.UID = "another-role"
	r := &removal{reader: f.kube, Client: f.kube, c: other}
	competing := &coh.DrainStatus{RequestID: uuid.NewString(), Phase: preparing, Cluster: "shared"}
	for _, phase := range []string{committing, awaitingRemoval, recovering} {
		if phase == awaitingRemoval {
			f.step(phase)
		}
		if phase == recovering {
			check(t, f.kube.Delete(f.ctx, f.pod()))
			f.step(phase)
		}
		ok, err := r.lease(f.ctx, competing)
		check(t, err)
		if ok {
			t.Fatal("concurrent role admitted during", phase)
		}
	}
}

func TestDrainExplicitResumeIsAttemptScoped(t *testing.T) {
	f := newDrain(t, 3)
	f.op.State = "TIMED_OUT"
	f.op.CanResume = true
	f.start()
	for _, attempt := range []int{2, 1, 1} {
		c := f.cr()
		c.Annotations = map[string]string{resumeAnnotation: fmt.Sprintf("%s/%d", f.op.ID, attempt)}
		check(t, f.kube.Update(f.ctx, c))
		f.step(draining)
		if attempt == 2 && f.resumes != 0 {
			t.Fatal("resumed wrong attempt")
		}
	}
	if f.resumes != 1 || f.cr().Status.Drain.Attempt != 2 || replicas(f.sts()) != 3 {
		t.Fatal("resume replayed or removed the member")
	}
}

func TestDrainPendingReplyReversal(t *testing.T) {
	f := newDrain(t, 2)
	f.drop = true
	f.start()
	f.scale(2)
	f.step(cancelling)
	f.step(cancelling)
	if len(f.requests) != 2 || f.requests[0] != f.requests[1] || f.cancels != 1 || replicas(f.sts()) != 2 {
		t.Fatal("withdrawal did not recover the pending admission")
	}
}

func TestDrainTLSAndCredentialFailures(t *testing.T) {
	for _, kind := range []string{"hostname", "client", "ca", "password"} {
		t.Run(kind, func(t *testing.T) {
			f := newDrain(t, 2)
			c := f.cr()
			switch kind {
			case "hostname":
				c.Drain().TLS.ServerName = "wrong.example"
			case "ca":
				c.Drain().TLS.CASecret.Key = "password"
			case "client":
				c.Drain().ClientCertificateSecret = "missing"
			case "password":
				c.Drain().BasicAuth.Password.Key = "missing"
			}
			check(t, f.kube.Update(f.ctx, c))
			f.step(preparing)
			f.step(preparing)
			if len(f.requests) != 0 || replicas(f.sts()) != 2 || !f.cr().Status.Conditions.GetCondition("ScaleInBlocked").IsTrue() {
				t.Fatal("insecure management fallback")
			}
		})
	}
}

func TestDrainRecoveryWaitsForSiblingRole(t *testing.T) {
	f := newDrain(t, 1)
	f.start()
	f.certify()
	f.step(awaitingRemoval)
	role := f.cr()
	role.Name = "other"
	role.UID = "other"
	role.ResourceVersion = ""
	role.Status = coh.CoherenceResourceStatus{}
	role.SetReplicas(2)
	check(t, f.kube.Create(f.ctx, role))
	check(t, f.kube.Delete(f.ctx, f.pod()))
	s := f.sts()
	s.Status = appsv1.StatefulSetStatus{ObservedGeneration: s.Generation}
	check(t, f.kube.Status().Update(f.ctx, s))
	f.step(recovering)
	if err := f.kube.Get(f.ctx, leaseKey("test", "shared"), &coordination.Lease{}); err != nil {
		t.Fatal("released before sibling recovery", err)
	}
}

func TestDrainReversalBeforeAdmission(t *testing.T) {
	f := newDrain(t, 3)
	s := f.sts()
	s.Status.ReadyReplicas = 2
	check(t, f.kube.Status().Update(f.ctx, s))
	f.step("")
	c := f.cr()
	if !c.Status.Conditions.IsTrueFor(coh.ConditionTypeScaleInBlocked) {
		t.Fatal("expected blocked scale-in while a member is unready")
	}
	c.SetReplicas(3)
	c.Status.Update(c, &s.Status)
	if c.Status.Conditions.GetCondition(coh.ConditionTypeScaleInBlocked) != nil {
		t.Fatal("blocked condition survived withdrawal")
	}
	c.Spec.Scaling.Drain = nil
	if handled, _, err := ReconcileDrain(f.ctx, nil, c); handled || err != nil {
		t.Fatal("ordinary scaling must not require management or a lease")
	}
}

func TestDrainClientCertificateRotation(t *testing.T) {
	f := newDrain(t, 2)
	// Pin the test certificate as the only accepted client identity.
	cert := f.server.TLS.Certificates[0]
	server := httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAnyClientCert,
		VerifyConnection: func(state tls.ConnectionState) error {
			if !state.PeerCertificates[0].Equal(f.server.Certificate()) {
				return errors.New("unexpected management client")
			}
			return nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	c := f.cr()
	c.Spec.Coherence.Management.Port = ptr.To(int32(server.Listener.Addr().(*net.TCPAddr).Port))
	c.Drain().ClientCertificateSecret = "client"
	check(t, f.kube.Update(f.ctx, c))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: "client"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
			corev1.TLSPrivateKeyKey: []byte("invalid"),
		},
	}
	check(t, f.kube.Create(f.ctx, secret))
	f.step(preparing)
	f.step(preparing)
	if !f.cr().Status.Conditions.IsTrueFor(coh.ConditionTypeScaleInBlocked) || len(f.requests) != 0 {
		t.Fatal("invalid client credentials did not block admission")
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	check(t, err)
	secret.Data[corev1.TLSPrivateKeyKey] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	check(t, f.kube.Update(f.ctx, secret))
	f.step(draining)
	f.step(draining)
	if len(f.requests) != 1 || f.cr().Status.Drain.OperationID != f.op.ID {
		t.Fatal("controller failed to recover after certificate rotation")
	}
}

func TestDrainRequiresUniquePodIdentity(t *testing.T) {
	for _, fault := range []string{"name", "ip", "duplicate", "missing", "reused"} {
		t.Run(fault, func(t *testing.T) {
			f := newDrain(t, 3)
			f.identityFault = fault
			f.step(preparing)
			f.step(preparing)
			if !f.cr().Status.Conditions.IsTrueFor(coh.ConditionTypeScaleInBlocked) || len(f.requests) != 0 || replicas(f.sts()) != 3 {
				t.Fatal("unverified member accepted for removal")
			}
		})
	}
}

func TestDrainRechecksPodMappingBeforeCommit(t *testing.T) {
	f := newDrain(t, 3)
	f.start()
	f.certify()
	f.Lock()
	f.identityFault = "reused"
	f.Unlock()
	f.step(committing)
	if replicas(f.sts()) != 3 || !f.cr().Status.Conditions.IsTrueFor(coh.ConditionTypeScaleInBlocked) {
		t.Fatal("stale member was allowed to authorize Pod removal")
	}
}

// beforeDrainStatus allows an outstanding Lease create to finish between a
// withdrawal's check for the Lease and the write that clears its request.
type beforeDrainStatus struct {
	client.Client
	before func()
}

func (k beforeDrainStatus) Status() client.SubResourceWriter {
	k.before()
	return k.Client.Status()
}

func TestDrainReversalOverlapsLeaseAcquisition(t *testing.T) {
	f := newDrain(t, 3)
	f.step(preparing)
	first := f.cr()
	old := &removal{Client: f.kube, reader: f.kube, c: first}
	f.scale(3)
	check(t, f.run(beforeDrainStatus{Client: f.kube, before: func() {
		_, err := old.lease(f.ctx, first.Status.Drain)
		check(t, err)
	}}))
	if f.cr().Status.Drain != nil || replicas(f.sts()) != 3 {
		t.Fatal("withdrawal did not clear the original plan")
	}

	// A new leader must make progress without deleting a live request's Lease.
	f.scale(2)
	f.step(preparing)
	f.step(preparing) // discard the orphan and retry acquisition
	f.step(draining)
	d := f.cr().Status.Drain
	l := &coordination.Lease{}
	check(t, f.kube.Get(f.ctx, leaseKey("test", "shared"), l))
	if d.RequestID == first.Status.Drain.RequestID || ptr.Deref(l.Spec.HolderIdentity, "") != d.RequestID {
		t.Fatal("new scale-in stranded behind a withdrawn request")
	}
}

func TestDrainStaleLeaseReadCannotDeleteReplacement(t *testing.T) {
	f := newDrain(t, 3)
	f.step(preparing)
	f.step(draining)
	key := leaseKey("test", "shared")
	stale := &coordination.Lease{}
	check(t, f.kube.Get(f.ctx, key, stale))
	replacement := stale.DeepCopy()
	replacement.Spec.HolderIdentity = ptr.To(uuid.NewString())
	check(t, f.kube.Update(f.ctx, replacement))
	c := f.cr()
	c.Status.Drain.RequestID = *replacement.Spec.HolderIdentity
	check(t, f.kube.Status().Update(f.ctx, c))
	r := &removal{Client: f.kube, reader: f.kube}
	if _, err := r.validateLeaseOwner(f.ctx, stale); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict cleaning up a stale Lease version, got %v", err)
	}
	check(t, f.kube.Get(f.ctx, key, &coordination.Lease{}))
}

func TestDrainCleansUpLateLeaseWithoutAnotherScaleRequest(t *testing.T) {
	f := newDrain(t, 3)
	f.step(preparing)
	c := f.cr()
	// The API server applied Create but the leader lost the reply. By the
	// time the next reconcile runs, the original request has been withdrawn.
	key := leaseKey(c.Namespace, c.Status.Drain.Cluster)
	l := &coordination.Lease{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: key.Name,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(c, coh.GroupVersion.WithKind("Coherence"))},
	}}
	l.Spec.HolderIdentity = ptr.To(c.Status.Drain.RequestID)
	f.scale(3)
	f.step("")
	check(t, f.kube.Create(f.ctx, l))
	f.step("")
	if err := f.kube.Get(f.ctx, key, &coordination.Lease{}); !apierrors.IsNotFound(err) {
		t.Fatal("stale Lease still blocks sibling roles", err)
	}
}
