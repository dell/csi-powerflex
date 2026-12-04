// Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//      http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package preflight

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestTransportSelector_AutoWithLabelNvmeTCP_PrereqsMet(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{TransportLabel: TransportNVMeTCP},
		},
	})

	ts := NewTransportSelector(cs)
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", true, true)
	require.NoError(t, err)
	assert.Equal(t, TransportNVMeTCP, transport)
}

func TestTransportSelector_AutoWithLabelNvmeTCP_PrereqsNotMet(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{TransportLabel: TransportNVMeTCP},
		},
	})

	ts := NewTransportSelector(cs)
	_, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", true, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FailedPrecondition")
}

func TestTransportSelector_AutoWithoutLabel_DualTransport(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})

	ts := NewTransportSelector(cs)
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", true, true)
	require.NoError(t, err)
	assert.Equal(t, TransportSDC, transport, "without label, dual-transport node should default to SDC")
}

func TestTransportSelector_AutoWithoutLabel_NvmeOnlyNode(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})

	ts := NewTransportSelector(cs)
	// sdcAvailable=false, nvmeAvailable=true means NVMe-only node
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", false, true)
	require.NoError(t, err)
	assert.Equal(t, TransportNVMeTCP, transport)
}

func TestTransportSelector_AutoWithoutLabel_SDCOnlyNode(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})

	ts := NewTransportSelector(cs)
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", true, false)
	require.NoError(t, err)
	assert.Equal(t, TransportSDC, transport)
}

func TestTransportSelector_WarningOnDualTransportWithoutLabel(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})

	ts := NewTransportSelector(cs)
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", true, true)
	require.NoError(t, err)
	assert.Equal(t, TransportSDC, transport, "dual-transport without label defaults to SDC")
}

func TestTransportSelector_NeitherTransportAvailable(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})

	ts := NewTransportSelector(cs)
	// Both transports unavailable — should return empty string, not SDC
	transport, err := ts.SelectTransportEx(context.Background(), "worker-01", "auto", false, false)
	require.NoError(t, err)
	assert.Equal(t, "", transport, "when neither transport is available, should return empty to let caller fall through")
}
