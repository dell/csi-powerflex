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
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const annotationPrefix = "csi-vxflexos.dellemc.com/"

func createFakeNode(t *testing.T, name string) *fake.Clientset {
	t.Helper()
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
	return cs
}

func TestAnnotationWriter_WritesStatus(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{{Status: Pass, CheckName: "kernel-modules"}},
		Timestamp:    time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC),
	}

	writer := NewAnnotationWriter(cs)
	err := writer.Write(context.Background(), report)
	require.NoError(t, err)

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	// AnnotationStatus now holds the FinalStatus. With no driver annotation yet,
	// ComputeFinalStatus("pass", "") → "driver-pending".
	assert.Equal(t, string(FinalStatusDriverPending), node.Annotations[annotationPrefix+"preflight-status"])
	// The host-level result is preserved in its own annotation.
	assert.Equal(t, "pass", node.Annotations[annotationPrefix+"preflight-host-checks-status"])
}

func TestAnnotationWriter_WritesDuration(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{
			{Status: Pass, CheckName: "check-a", Duration: 150 * time.Millisecond},
			{Status: Pass, CheckName: "check-b", Duration: 50 * time.Millisecond},
		},
		Timestamp: time.Now(),
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.NotEmpty(t, node.Annotations[annotationPrefix+"preflight-duration"])
}

func TestAnnotationWriter_WritesCheckCount(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{
			{Status: Pass, CheckName: "a"},
			{Status: Pass, CheckName: "b"},
			{Status: Warn, CheckName: "c"},
		},
		Timestamp: time.Now(),
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "3", node.Annotations[annotationPrefix+"preflight-checks"])
}

func TestAnnotationWriter_WritesFailedChecks(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Fail,
		CheckResults: []CheckResult{
			{Status: Fail, CheckName: "kernel-modules"},
			{Status: Pass, CheckName: "nvme-cli-version"},
			{Status: Fail, CheckName: "nvme-multipath"},
		},
		Timestamp: time.Now(),
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "kernel-modules,nvme-multipath", node.Annotations[annotationPrefix+"preflight-failed"])
}

func TestAnnotationWriter_WritesTimestamp(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	ts := time.Date(2026, 11, 9, 14, 30, 0, 0, time.UTC)
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{{Status: Pass, CheckName: "a"}},
		Timestamp:    ts,
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, ts.Format(time.RFC3339), node.Annotations[annotationPrefix+"preflight-timestamp"])
}

func TestAnnotationWriter_UpdatesOnReRun(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	writer := NewAnnotationWriter(cs)

	report1 := NodeReport{
		NodeName: "worker-01", OverallStatus: Fail,
		CheckResults: []CheckResult{{Status: Fail, CheckName: "kernel-modules"}},
		Timestamp:    time.Now(),
	}
	require.NoError(t, writer.Write(context.Background(), report1))

	report2 := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{{Status: Pass, CheckName: "kernel-modules"}},
		Timestamp:    time.Now().Add(time.Minute),
	}
	require.NoError(t, writer.Write(context.Background(), report2))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	// FinalStatus: host-checks pass, no driver yet → driver-pending.
	assert.Equal(t, string(FinalStatusDriverPending), node.Annotations[annotationPrefix+"preflight-status"],
		"annotation should be updated, not duplicated")
	// Host-checks-specific annotation must reflect the new Job result.
	assert.Equal(t, "pass", node.Annotations[annotationPrefix+"preflight-host-checks-status"])
	assert.Equal(t, "", node.Annotations[annotationPrefix+"preflight-failed"],
		"failed list should be cleared on pass")
	assert.Empty(t, node.Annotations[annotationPrefix+"preflight-remediation"],
		"remediation should be cleared when all checks pass")
}

func TestAnnotationWriter_WritesRemediationJSON(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Fail,
		CheckResults: []CheckResult{
			{Status: Fail, CheckName: "kernel-modules", Message: "missing nvme_tcp",
				Remediation: "modprobe nvme_tcp", Priority: 10},
			{Status: Fail, CheckName: "nvme-cli-version", Message: "not installed",
				Remediation: "sudo dnf install -y nvme-cli", Priority: 20},
		},
		Timestamp: time.Now(),
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	remJSON := node.Annotations[annotationPrefix+"preflight-remediation"]
	assert.NotEmpty(t, remJSON, "remediation annotation should be set for failures")

	// Verify it's valid JSON with the right structure
	var remReport RemediationReport
	require.NoError(t, json.Unmarshal([]byte(remJSON), &remReport))
	assert.Len(t, remReport.Items, 2)
	assert.Equal(t, "kernel-modules", remReport.Items[0].FailedCheck)
	assert.Equal(t, "nvme-cli-version", remReport.Items[1].FailedCheck)
}

func TestAnnotationWriter_RemediationClearedOnReRunPass(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	writer := NewAnnotationWriter(cs)

	// First run: failure with remediation
	report1 := NodeReport{
		NodeName: "worker-01", OverallStatus: Fail,
		CheckResults: []CheckResult{
			{Status: Fail, CheckName: "kernel-modules", Remediation: "fix it", Priority: 10},
		},
		Timestamp: time.Now(),
	}
	require.NoError(t, writer.Write(context.Background(), report1))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.NotEmpty(t, node.Annotations[annotationPrefix+"preflight-remediation"])

	// Second run: all pass — remediation should be cleared
	report2 := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{
			{Status: Pass, CheckName: "kernel-modules", Priority: 10},
		},
		Timestamp: time.Now().Add(time.Minute),
	}
	require.NoError(t, writer.Write(context.Background(), report2))

	node, _ = cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	_, hasRemediation := node.Annotations[annotationPrefix+"preflight-remediation"]
	assert.False(t, hasRemediation, "remediation annotation should be removed when all checks pass")
}

// TestAnnotationWriter_DurationExcludesArrayConnectivity verifies that the
// preflight-duration annotation only sums host-level check durations.
// The array-connectivity check is driver-owned and must not inflate the annotation.
func TestAnnotationWriter_DurationExcludesArrayConnectivity(t *testing.T) {
	cs := createFakeNode(t, "worker-01")
	report := NodeReport{
		NodeName:      "worker-01",
		OverallStatus: Pass,
		CheckResults: []CheckResult{
			{Status: Pass, CheckName: "kernel-modules", Duration: 100 * time.Millisecond},
			{Status: Pass, CheckName: "nvme-cli", Duration: 200 * time.Millisecond},
			// array-connectivity is driver-owned: its duration must NOT be included.
			{Status: Pass, CheckName: CheckerNameArrayConnectivity, Duration: 10 * time.Second},
		},
		Timestamp: time.Now(),
	}

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	durStr := node.Annotations[annotationPrefix+"preflight-duration"]
	require.NotEmpty(t, durStr, "duration annotation must be set")

	var durSec float64
	_, err := fmt.Sscanf(durStr, "%f", &durSec)
	require.NoError(t, err)
	// Host-only sum = 0.3 s. If array-connectivity (10 s) were included this would be ~10.3.
	assert.InDelta(t, 0.3, durSec, 0.05, "duration must include host-only checks, not array-connectivity")
}
