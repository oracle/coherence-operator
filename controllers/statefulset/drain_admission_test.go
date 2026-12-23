/*
 * Copyright (c) 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * https://oss.oracle.com/licenses/upl.
 */
package statefulset

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	coh "github.com/oracle/coherence-operator/api/v1"
	autoscaling "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// Exercise the example, CEL constraints, status pruning and /scale on an
// isolated API server. Never fall back to a configured cluster.
func TestDrainAdmissionAndScale(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run isolated admission tests")
	}
	env := &envtest.Environment{UseExistingCluster: ptr.To(false), CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	check(t, err)
	t.Cleanup(func() { check(t, env.Stop()) })
	scheme := runtime.NewScheme()
	check(t, coh.AddToScheme(scheme))
	check(t, corev1.AddToScheme(scheme))
	check(t, autoscaling.AddToScheme(scheme))
	k, err := client.New(cfg, client.Options{Scheme: scheme})
	check(t, err)
	data, err := os.ReadFile("../../examples/097_safe_scale_in/storage.yaml")
	check(t, err)
	rendered := strings.NewReplacer("${NAMESPACE}", "drain-test", "${COHERENCE_IMAGE}", "example.test/storage:27.01").Replace(string(data))
	var c coh.Coherence
	check(t, yaml.UnmarshalStrict([]byte(rendered), &c))
	ctx := t.Context()
	check(t, k.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: c.Namespace}}))
	check(t, k.Create(ctx, &c))
	key := client.ObjectKeyFromObject(&c)
	check(t, k.Get(ctx, key, &c))
	if c.Drain() == nil || c.Drain().ClientCertificateSecret != "management-client" || c.Drain().TLS.CASecret.Key != "ca.pem" || c.Drain().Timeout != "5m" || c.Spec.Coherence.GetManagementPort() != 30000 {
		t.Fatal("pruned drain settings")
	}
	for _, change := range []func(*coh.Coherence){
		func(x *coh.Coherence) { x.Spec.Scaling.Policy = ptr.To(coh.ParallelScaling) },
		func(x *coh.Coherence) { x.Spec.Scaling.Policy = ptr.To(coh.ScalingPolicy("Unknown")) },
		func(x *coh.Coherence) {
			x.Spec.Coherence.StorageEnabled = ptr.To(false)
			x.Spec.Scaling.Policy = nil
		},
		func(x *coh.Coherence) { x.Drain().Timeout = "0s" },
		func(x *coh.Coherence) { x.Drain().Timeout = "169h" },
		func(x *coh.Coherence) { x.Drain().TLS.ServerName = "" },
		func(x *coh.Coherence) { x.Drain().BasicAuth.Password.Key = "" },
	} {
		invalid := c.DeepCopy()
		change(invalid)
		if err := k.Update(ctx, invalid); !apierrors.IsInvalid(err) {
			t.Fatalf("expected invalid configuration, got %v", err)
		}
	}
	c.Status.Replicas = 3
	c.Status.ObservedReplicas = 4
	c.Status.Drain = &coh.DrainStatus{Phase: committing, Cluster: "shared", StatefulSetUID: "set", Pod: "storage-3", PodUID: "pod", ContainerID: "jvm", TargetUID: "member", RequestID: "retry", OperationID: "operation", From: 4, TimeoutMillis: 300000, Port: 30000, Connection: *c.Drain()}
	check(t, k.Status().Update(ctx, &c))
	stored := &coh.Coherence{}
	check(t, k.Get(ctx, key, stored))
	if d := stored.Status.Drain; d == nil || d.Connection.BasicAuth.Password.Name != "management-auth" || d.OperationID != "operation" || d.Phase != committing {
		t.Fatal("pruned persisted drain")
	}
	scale := &autoscaling.Scale{}
	check(t, k.SubResource("scale").Get(ctx, stored, scale))
	if scale.Status.Replicas != 4 || scale.Spec.Replicas != 3 {
		t.Fatalf("incorrect scale: %+v", scale)
	}
}
