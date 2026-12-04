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
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func csiNodeWithTopology(nodeName string, topologyKeys []string) *storagev1.CSINode {
	return &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		Spec: storagev1.CSINodeSpec{
			Drivers: []storagev1.CSINodeDriver{
				{
					Name:         CSIDriverName,
					NodeID:       "node-id-" + nodeName,
					TopologyKeys: topologyKeys,
				},
			},
		},
	}
}

func TestDriverStatusReader_NVMeTCPTopologyFound(t *testing.T) {
	cs := fake.NewSimpleClientset(csiNodeWithTopology("worker-01", []string{
		"csi-vxflexos.dellemc.com/sys-123-nvmetcp",
	}))

	reader := NewDriverStatusReader(cs)
	result, err := reader.ReadArrayStatus(context.Background(), "worker-01")
	require.NoError(t, err)
	assert.True(t, result.DriverFound)
	assert.True(t, result.NVMeTCPTopologyFound)
	assert.Contains(t, result.TopologyKeys, "csi-vxflexos.dellemc.com/sys-123-nvmetcp")
}

func TestDriverStatusReader_SDCOnlyTopology(t *testing.T) {
	cs := fake.NewSimpleClientset(csiNodeWithTopology("worker-01", []string{
		"csi-vxflexos.dellemc.com/sys-123",
	}))

	reader := NewDriverStatusReader(cs)
	result, err := reader.ReadArrayStatus(context.Background(), "worker-01")
	require.NoError(t, err)
	assert.True(t, result.DriverFound)
	assert.False(t, result.NVMeTCPTopologyFound, "SDC-only topology should not show NVMe/TCP")
}

func TestDriverStatusReader_DriverNotFound(t *testing.T) {
	// CSINode exists but with a different driver
	csiNode := &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
		Spec: storagev1.CSINodeSpec{
			Drivers: []storagev1.CSINodeDriver{
				{Name: "other-driver.example.com", NodeID: "n1"},
			},
		},
	}
	cs := fake.NewSimpleClientset(csiNode)

	reader := NewDriverStatusReader(cs)
	result, err := reader.ReadArrayStatus(context.Background(), "worker-01")
	require.NoError(t, err)
	assert.False(t, result.DriverFound)
	assert.False(t, result.NVMeTCPTopologyFound)
}

func TestDriverStatusReader_CSINodeNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset() // no CSINode objects

	reader := NewDriverStatusReader(cs)
	_, err := reader.ReadArrayStatus(context.Background(), "worker-01")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CSINode")
}

func TestDriverStatusReader_ToCheckResult_Pass(t *testing.T) {
	reader := &DriverStatusReader{}
	result := reader.ToCheckResult(ArrayCheckResult{
		DriverFound:          true,
		NVMeTCPTopologyFound: true,
		TopologyKeys:         []string{"csi-vxflexos.dellemc.com/sys-123-nvmetcp"},
	})
	assert.Equal(t, Pass, result.Status)
	assert.Equal(t, CheckerNameArrayConnectivity, result.CheckName)
}

func TestDriverStatusReader_ToCheckResult_DriverNotRunning(t *testing.T) {
	reader := &DriverStatusReader{}
	result := reader.ToCheckResult(ArrayCheckResult{DriverFound: false})
	assert.Equal(t, Fail, result.Status)
	assert.Contains(t, result.Remediation, "driver is deployed and running")
}

func TestDriverStatusReader_ToCheckResult_NoNVMeTopology(t *testing.T) {
	reader := &DriverStatusReader{}
	result := reader.ToCheckResult(ArrayCheckResult{
		DriverFound:          true,
		NVMeTCPTopologyFound: false,
		TopologyKeys:         []string{"csi-vxflexos.dellemc.com/sys-123"},
	})
	assert.Equal(t, Fail, result.Status)
	assert.Contains(t, result.Remediation, "Array version is below 4.0")
}

func TestDriverStatusReader_MultipleDrivers(t *testing.T) {
	csiNode := &storagev1.CSINode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
		Spec: storagev1.CSINodeSpec{
			Drivers: []storagev1.CSINodeDriver{
				{Name: "other-driver", NodeID: "n1"},
				{Name: CSIDriverName, NodeID: "n1", TopologyKeys: []string{"csi-vxflexos.dellemc.com/sys-456-nvmetcp"}},
			},
		},
	}
	cs := fake.NewSimpleClientset(csiNode)

	reader := NewDriverStatusReader(cs)
	result, err := reader.ReadArrayStatus(context.Background(), "worker-01")
	require.NoError(t, err)
	assert.True(t, result.DriverFound)
	assert.True(t, result.NVMeTCPTopologyFound)
}
