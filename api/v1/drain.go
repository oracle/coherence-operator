/*
 * Copyright (c) 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * https://oss.oracle.com/licenses/upl.
 */
package v1

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// DrainSpec requires Coherence 27.01 or later and authenticated HTTPS management.
// +kubebuilder:validation:XValidation:rule="has(self.tls.serverName) && size(self.tls.serverName) > 0",message="drain requires a verified management server name"
type DrainSpec struct {
	// Timeout bounds one evacuation attempt. A timeout keeps the member alive.
	// +optional
	// +kubebuilder:default="5m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0.001s') && duration(self) <= duration('168h')",message="use a duration between 1ms and 168h"
	Timeout string `json:"timeout,omitempty"`
	// ClientCertificateSecret names a kubernetes.io/tls Secret with tls.crt and tls.key
	// when the management server requires mutual TLS.
	// +optional
	ClientCertificateSecret string `json:"clientCertificateSecret,omitempty"`
	// BasicAuth references the management credentials in this namespace.
	BasicAuth HTTPBasicAuth `json:"basicAuth"`
	// TLS supplies the trusted management CA and verified DNS name.
	TLS HTTPClientTLS `json:"tls"`
}

// Drain returns the required scale-in policy, if configured.
func (in *Coherence) Drain() *DrainSpec {
	if in.Spec.Scaling == nil {
		return nil
	}
	return in.Spec.Scaling.Drain
}

// DrainTimeout checks the policy even when server-side validation is unavailable.
func (in *Coherence) DrainTimeout() (time.Duration, error) {
	d := in.Drain()
	policy := in.Spec.GetEffectiveScalingPolicy()
	if d == nil || (policy != SafeScaling && policy != ParallelUpSafeDownScaling) {
		return 0, fmt.Errorf("drain requires Safe or ParallelUpSafeDown scaling")
	}
	timeout := 5 * time.Minute
	if d.Timeout != "" {
		var err error
		timeout, err = time.ParseDuration(d.Timeout)
		if err != nil || timeout < time.Millisecond || timeout > 7*24*time.Hour {
			return 0, fmt.Errorf("drain timeout must be between 1ms and 168h")
		}
	}
	if d.TLS.ServerName == "" {
		return 0, fmt.Errorf("drain requires a verified management server name")
	}
	return timeout, nil
}

// DrainStatus records a single removal, including enough information to recover
// a lost response or withdraw the operation after a configuration change.
type DrainStatus struct {
	Phase          string          `json:"phase"`
	Cluster        string          `json:"cluster"`
	Generation     int64           `json:"generation"`
	StatefulSetUID types.UID       `json:"statefulSetUid"`
	From           int32           `json:"from"`
	Pod            string          `json:"pod"`
	PodUID         types.UID       `json:"podUid"`
	ContainerID    string          `json:"containerId"`
	RestartCount   int32           `json:"restartCount"`
	TargetUID      string          `json:"targetUid,omitempty"`
	RequestID      string          `json:"requestId"`
	OperationID    string          `json:"operationId,omitempty"`
	Attempt        int32           `json:"attempt,omitempty"`
	State          string          `json:"state,omitempty"`
	Services       []DrainProgress `json:"services,omitempty"`
	TimeoutMillis  int64           `json:"timeoutMillis"`
	Port           int32           `json:"port"`
	// Connection contains references only. Secret values are never stored here.
	Connection DrainSpec `json:"connection"`
}

// DrainProgress reports pending storage work for an affected service.
type DrainProgress struct {
	Service              string `json:"service"`
	RemainingOwnership   int32  `json:"remainingOwnership"`
	TransferParticipants int32  `json:"transferParticipants"`
}
