/*
 * Copyright (c) 2026, Oracle and/or its affiliates.
 * Licensed under the Universal Permissive License v 1.0 as shown at
 * https://oss.oracle.com/licenses/upl.
 */
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	coh "github.com/oracle/coherence-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
)

// MemberDrain uses one Pod's management endpoint even after readiness changes.
// Construct a fresh client each reconcile to pick up rotated Secrets.
type MemberDrain struct {
	client        *http.Client
	base          string
	authorization string
	podName       string
	podIP         net.IP
}

// DrainInfo is the read-only protocol and member identity response.
type DrainInfo struct {
	ProtocolVersion int    `json:"protocolVersion"`
	TargetUID       string `json:"targetUid"`
	ID              string `json:"id"`
	Draining        bool   `json:"draining"`
}

// DrainOperation is the current member observation, including rejected admissions.
type DrainOperation struct {
	ID          string              `json:"id"`
	TargetUID   string              `json:"targetUid"`
	State       string              `json:"state"`
	Attempt     int32               `json:"attempt"`
	ReadyToStop bool                `json:"readyToStop"`
	CanCancel   bool                `json:"canCancel"`
	CanResume   bool                `json:"canResume"`
	Rejected    bool                `json:"rejected"`
	Blockers    []string            `json:"blockers"`
	Services    []coh.DrainProgress `json:"services"`
}

// NewMemberDrain creates an authenticated, Pod-specific management client.
func (in *CoherenceProbe) NewMemberDrain(ctx context.Context, pod *corev1.Pod, d *coh.DrainStatus) (*MemberDrain, error) {
	if net.ParseIP(pod.Status.PodIP) == nil || d.Port < 1 || d.Port > 65535 || d.Connection.TLS.ServerName == "" {
		return nil, fmt.Errorf("invalid drain management endpoint")
	}
	req := &http.Request{Header: make(http.Header)}
	cl, err := in.authenticatedClient(ctx, pod.Namespace, req, &d.Connection.TLS, &d.Connection.BasicAuth, d.Connection.ClientCertificateSecret)
	if err != nil {
		return nil, err
	}
	cl.Timeout = 5 * time.Second
	return &MemberDrain{
		client: cl, podName: pod.Name, podIP: net.ParseIP(pod.Status.PodIP),
		base:          "https://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(d.Port))) + "/management/coherence/cluster",
		authorization: req.Header.Get("Authorization"),
	}, nil
}

func (m *MemberDrain) request(ctx context.Context, path string, body any, out any) error {
	method, want := http.MethodGet, http.StatusOK
	var data []byte
	if body != nil {
		method, want = http.MethodPost, http.StatusAccepted
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, m.base+path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("invalid management request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", m.authorization)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("management %s", transportDiagnostic(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return fmt.Errorf("management %s returned HTTP %d", method, resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, out) != nil {
		return fmt.Errorf("invalid or incomplete management response")
	}
	return nil
}

// A management request can be forwarded to another JVM. The cluster MBean's
// localMemberId then identifies that JVM, even when we contacted the Pod IP.
type drainMember struct {
	NodeID  json.Number `json:"nodeId"`
	Name    string      `json:"memberName"`
	Address string      `json:"unicastAddress"`
	UID     string      `json:"UID"`
}

func (m *MemberDrain) matches(member drainMember) bool {
	// InetAddress.toString() returns "host/address" or "/address".
	ip := member.Address[strings.LastIndexByte(member.Address, '/')+1:]
	return member.Name == m.podName && m.podIP.Equal(net.ParseIP(ip))
}

// Discover binds the management operation to this Pod and this incarnation.
func (m *MemberDrain) Discover(ctx context.Context, cluster string) (DrainInfo, error) {
	const fields = "?fields=nodeId,memberName,unicastAddress,UID&links="
	var info DrainInfo
	var remote struct {
		ClusterName string `json:"clusterName"`
	}
	if err := m.request(ctx, "?fields=clusterName&links=", nil, &remote); err != nil {
		return info, err
	}
	if remote.ClusterName != cluster {
		return info, fmt.Errorf("management cluster mismatch")
	}
	var members struct {
		Items []drainMember `json:"items"`
	}
	if err := m.request(ctx, "/members"+fields, nil, &members); err != nil {
		return info, err
	}
	var target drainMember
	for _, member := range members.Items {
		if m.matches(member) {
			if target.Name != "" {
				return info, fmt.Errorf("multiple Coherence members match the target Pod")
			}
			target = member
		}
	}
	id, err := target.NodeID.Int64()
	if err != nil || id <= 0 || target.UID == "" {
		return info, fmt.Errorf("no unique Coherence member with the target Pod name and IP")
	}
	path := fmt.Sprintf("/members/%d", id)
	if err := m.request(ctx, path+"/drain", nil, &info); err != nil {
		return info, err
	}
	if info.ProtocolVersion != 1 || info.TargetUID == "" {
		return info, fmt.Errorf("member drain protocol 1 required")
	}
	// The Node MBean UID differs from the protocol targetUid. Bind them by
	// bracketing discovery with matching Node identities in case the ID is reused.
	var current drainMember
	if err := m.request(ctx, path+fields, nil, &current); err != nil {
		return info, err
	}
	if current.NodeID != target.NodeID || current.UID != target.UID || !m.matches(current) {
		return info, fmt.Errorf("Coherence member changed during drain discovery")
	}
	m.base += path + "/drain"
	return info, nil
}

// Observe starts or replays the original admission until its operation ID is known.
func (m *MemberDrain) Observe(ctx context.Context, d *coh.DrainStatus) (DrainOperation, error) {
	if d.OperationID == "" {
		return m.operation(ctx, d, "", map[string]any{"requestId": d.RequestID, "expectedTargetUid": d.TargetUID, "timeoutMillis": d.TimeoutMillis})
	}
	return m.operation(ctx, d, "/"+d.OperationID, nil)
}

// Resume requests a new attempt on the existing operation.
func (m *MemberDrain) Resume(ctx context.Context, d *coh.DrainStatus) (DrainOperation, error) {
	return m.operation(ctx, d, "/"+d.OperationID+"/resume", map[string]int64{"timeoutMillis": d.TimeoutMillis})
}

// Cancel withdraws a retained drain. Poll for acknowledgement.
func (m *MemberDrain) Cancel(ctx context.Context, d *coh.DrainStatus) (DrainOperation, error) {
	return m.operation(ctx, d, "/"+d.OperationID+"/cancel", struct{}{})
}

func (m *MemberDrain) operation(ctx context.Context, d *coh.DrainStatus, path string, body any) (DrainOperation, error) {
	var op DrainOperation
	if path != "" && !validOperationID(d.OperationID) {
		return op, fmt.Errorf("invalid drain operation ID")
	}
	if err := m.request(ctx, path, body, &op); err != nil {
		return op, err
	}
	if !validOperationID(op.ID) || d.OperationID != "" && op.ID != d.OperationID || op.TargetUID != d.TargetUID || op.Attempt < 1 || op.Attempt < d.Attempt || op.State == "" {
		return op, fmt.Errorf("drain operation or member identity mismatch")
	}
	return op, nil
}

func validOperationID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id && u != uuid.Nil
}
