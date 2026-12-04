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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

// TestIntegration_FullPreflightPipeline_AllPass simulates the full pipeline:
// host checks → annotation writer → PreflightCollector → Prometheus metrics.
func TestIntegration_FullPreflightPipeline_AllPass(t *testing.T) {
	// Setup mock filesystem with all modules present
	sysPath := t.TempDir()
	for _, mod := range []string{"nvme_core", "nvme_fabrics", "nvme_tcp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(sysPath, mod), 0o755))
	}
	// Setup multipath param
	paramDir := filepath.Join(sysPath, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paramDir, "multipath"), []byte("Y\n"), 0o644))

	// Create runner with checkers pointing to mock filesystem
	runner := NewPreflightRunner("worker-01")
	runner.Register(NewKernelModuleChecker(sysPath))
	runner.Register(NewMultipathChecker(sysPath))

	// Stub statFile so PackageChecker finds /sbin/nvme under nodeRootPath.
	origStat := statFile
	statFile = func(path string) (os.FileInfo, error) {
		if path == nodeRootPath+"/sbin/nvme" {
			return executableFile("nvme"), nil
		}
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { statFile = origStat })

	// Mock the package checker to return pass
	pkgChecker := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
	pkgChecker.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
		return []byte("nvme version 2.6 (git-478)"), nil
	}
	runner.Register(pkgChecker)

	// Run checks
	report := runner.Run(context.Background())
	assert.Equal(t, Pass, report.OverallStatus)
	assert.Equal(t, "worker-01", report.NodeName)
	assert.Len(t, report.CheckResults, 3)

	// Write annotations
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})
	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	// Verify annotations written
	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	// Host-checks annotation holds the Job's raw verdict.
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus])
	// FinalStatus: host=pass, driver not yet written → "driver-pending".
	assert.Equal(t, string(FinalStatusDriverPending), node.Annotations[AnnotationStatus])
	assert.Equal(t, "3", node.Annotations[AnnotationChecks])
	assert.Equal(t, "", node.Annotations[AnnotationFailed])

	// Simulate DriverStartupAnnotator writing driver pass → both sources pass → "ready".
	annotator := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, annotator.WriteDriverAnnotations(context.Background(), true, ""))

	// PreflightCollector reads annotations and exposes metrics
	reg := prometheus.NewRegistry()
	collector := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, collector.Collect(context.Background()))

	// Verify metrics: "ready" → gauge 1
	gaugeVal := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeVal, "ready should map to gauge value 1")
}

// TestIntegration_FullPreflightPipeline_MixedFailure simulates failures with remediation.
func TestIntegration_FullPreflightPipeline_MixedFailure(t *testing.T) {
	// Setup mock filesystem: missing nvme_tcp module
	sysPath := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(sysPath, "nvme_core"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sysPath, "nvme_fabrics"), 0o755))
	// nvme_tcp is intentionally missing

	runner := NewPreflightRunner("worker-02")
	runner.Register(NewKernelModuleChecker(sysPath))

	report := runner.Run(context.Background())
	assert.Equal(t, Fail, report.OverallStatus)
	assert.Contains(t, report.CheckResults[0].Message, "nvme_tcp")

	// Verify remediation report
	remReport := BuildRemediationReport(report.CheckResults, OSInfo{Distro: DistroRHEL})
	require.Len(t, remReport.Items, 1)
	assert.Equal(t, "kernel-modules", remReport.Items[0].FailedCheck)
	assert.NotEmpty(t, remReport.Items[0].Steps)

	// Write annotations
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-02"},
	})
	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-02", metav1.GetOptions{})
	// Host-checks annotation holds the fail verdict.
	assert.Equal(t, "fail", node.Annotations[AnnotationHostChecksStatus])
	// FinalStatus: host=fail → "not-ready" (regardless of liveness).
	assert.Equal(t, string(FinalStatusNotReady), node.Annotations[AnnotationStatus])
	assert.Contains(t, node.Annotations[AnnotationFailed], "kernel-modules")

	// Collector should report not-ready (gauge=2)
	reg := prometheus.NewRegistry()
	collector := NewPreflightCollector(cs, "worker-02", reg)
	require.NoError(t, collector.Collect(context.Background()))
	assert.Equal(t, float64(2), getGaugeValue(t, reg, "csm_migration_node_status"))
}

// TestIntegration_TransportLabel_AutoMode tests transport selection with label.
func TestIntegration_TransportLabel_AutoMode(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-nvme",
			Labels: map[string]string{TransportLabel: TransportNVMeTCP},
		},
	})

	ts := NewTransportSelector(cs)
	transport, err := ts.SelectTransportEx(context.Background(), "worker-nvme", "auto", true, true)
	require.NoError(t, err)
	assert.Equal(t, TransportNVMeTCP, transport)
}

// TestIntegration_MigrationHook_TopologyKeyDetection verifies the three-condition
// migration detection gate (ER FR-4.2 / FR-6.2):
//
//  1. PV.spec.nodeAffinity must contain an NVMe/TCP topology key ("-nvmetcp" suffix).
//  2. PV must carry AnnotationOriginalAffinityKey (set by the operator in the runbook
//     before patching affinity to NVMe). A freshly provisioned NVMe/TCP PV never
//     has this label — no driver-side auto-detection required.
//  3. The node must carry the migration-preflight=true label (active migration window).
//
// Without all three conditions no cutover events fire — protecting post-migration
// day-2 restarts and freshly provisioned NVMe/TCP volumes from false positives.
func TestIntegration_MigrationHook_TopologyKeyDetection(t *testing.T) {
	// Migrated PV: NVMe/TCP affinity key + AnnotationOriginalAffinityKey set by operator.
	nvmePV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pv-nvme",
			Annotations: map[string]string{
				AnnotationOriginalAffinityKey: "csi-vxflexos.dellemc.com/sys-abc",
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "csi-vxflexos.dellemc.com/sys-abc-nvmetcp",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"csi-vxflexos.dellemc.com/sys-abc-nvmetcp"},
								},
							},
						},
					},
				},
			},
		},
	}
	// Plain SDC PV — no NVMe/TCP key, no annotation.
	sdcPV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-sdc"},
		Spec: corev1.PersistentVolumeSpec{
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "csi-vxflexos.dellemc.com/sys-abc",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"csi-vxflexos.dellemc.com/sys-abc"},
								},
							},
						},
					},
				},
			},
		},
	}
	// Freshly provisioned NVMe/TCP PV — has the NVMe key but NO annotation.
	freshNVMePV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-fresh-nvme"}, // no annotation
		Spec: corev1.PersistentVolumeSpec{
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "csi-vxflexos.dellemc.com/sys-abc-nvmetcp",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"csi-vxflexos.dellemc.com/sys-abc-nvmetcp"},
								},
							},
						},
					},
				},
			},
		},
	}

	// --- Case 1: migrated PV + labeled node (migration window active) → true ---
	labeledWorker := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{MigrationLabel: "true"},
		},
	}
	cs := fake.NewSimpleClientset(nvmePV, sdcPV, freshNVMePV, labeledWorker)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-nvme")
	require.NoError(t, err)
	assert.True(t, isMig, "migrated PV + labeled node: must be detected as active migration cutover")

	isSDC, err := hook.IsMigrationVolume(context.Background(), "pv-sdc")
	require.NoError(t, err)
	assert.False(t, isSDC, "SDC PV + labeled node: must not be detected as migration (no NVMe/TCP key)")

	// --- Case 2: fresh NVMe/TCP PV during migration window → false (Gate 2) ---
	// This is the false-positive that was observed: a PV provisioned fresh on the
	// NVMe node while worker-2 was cordoned. It has the NVMe affinity key but was
	// never on SDC, so the operator never set AnnotationOriginalAffinityKey on it.
	isFreshMig, err := hook.IsMigrationVolume(context.Background(), "pv-fresh-nvme")
	require.NoError(t, err)
	assert.False(t, isFreshMig,
		"freshly provisioned NVMe/TCP PV must NOT trigger cutover events even during migration window")

	// --- Case 3: migrated PV + unlabeled node (migration window closed) → false ---
	unlabeledWorker := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-02"}, // no migration label
	}
	cs2 := fake.NewSimpleClientset(nvmePV, unlabeledWorker)
	hook2 := NewMigrationHook(cs2, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-02")

	isMigNoLabel, err := hook2.IsMigrationVolume(context.Background(), "pv-nvme")
	require.NoError(t, err)
	assert.False(t, isMigNoLabel,
		"migrated PV + unlabeled node: must NOT fire cutover events after migration window is closed")
}

// TestIntegration_AnnotationBridge_MetricsExposure tests the annotation bridge.
// The gauge is now computed from the two raw annotations (AnnotationHostChecksStatus +
// AnnotationDriverStatus) rather than from the pre-computed AnnotationStatus, so both
// raw annotations must be present and passing for the gauge to report 1.
func TestIntegration_AnnotationBridge_MetricsExposure(t *testing.T) {
	ts := time.Now().Format(time.RFC3339)
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationStatus:           string(FinalStatusReady),
		AnnotationDuration:         "12.500",
		AnnotationTimestamp:        ts,
		AnnotationChecks:           "3",
		AnnotationFailed:           "",
	}))

	reg := prometheus.NewRegistry()
	collector := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, collector.Collect(context.Background()))

	assert.Equal(t, float64(1), getGaugeValue(t, reg, "csm_migration_node_status"))
	assert.InDelta(t, 12.5, getHistogramSampleSum(t, reg, "csm_migration_preflight_duration_seconds"), 0.001)
}

// TestIntegration_K8sEvents_OnCorrectObjects tests events on Node/PVC/Pod.
// Preflight events use the synchronous direct-API path (EmitPreflightEvent).
// Cutover and post-validation events continue to use the async recorder path.
func TestIntegration_K8sEvents_OnCorrectObjects(t *testing.T) {
	cs := fake.NewSimpleClientset()
	rec := record.NewFakeRecorder(10)
	emitter := NewMigrationEventEmitter(rec, cs)
	ctx := context.Background()

	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Namespace: "default"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-1", Namespace: "default"}}

	require.NoError(t, emitter.EmitPreflightEvent(ctx, "worker-01", EventPreflightStarted, corev1.EventTypeNormal, "Preflight validation started"))
	require.NoError(t, emitter.EmitPreflightEvent(ctx, "worker-01", EventPreflightPassed, corev1.EventTypeNormal, "all checks passed"))
	emitter.EmitCutoverStarted(pvc)
	emitter.EmitCutoverCompleted(pvc)
	emitter.EmitPostValidationPassed(pod)

	// Preflight events land in the fake API server synchronously.
	apiEvents, listErr := cs.CoreV1().Events("default").List(ctx, metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, apiEvents.Items, 2)
	reasons := []string{apiEvents.Items[0].Reason, apiEvents.Items[1].Reason}
	assert.ElementsMatch(t, []string{EventPreflightStarted, EventPreflightPassed}, reasons)

	// Cutover / post-validation events land in the recorder channel.
	recEvents := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		recEvents = append(recEvents, <-rec.Events)
	}
	assert.Contains(t, recEvents[0], EventCutoverStarted)
	assert.Contains(t, recEvents[1], EventCutoverCompleted)
	assert.Contains(t, recEvents[2], EventPostValidationPassed)
}

// TestIntegration_StructuredJSONLog tests log output format.
func TestIntegration_StructuredJSONLog(t *testing.T) {
	entry := NewMigrationLogEntry("preflight", "worker-01", "", "nvmetcp", "kernel-modules", "pass")
	data, err := json.Marshal(entry)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Len(t, parsed, 6, "should have exactly 6 fields")
	assert.Equal(t, "preflight", parsed["migration_phase"])

	// Verify no sensitive data in sanitized messages
	sensitiveMsg := fmt.Sprintf("Connected to %s with nqn.2014-08.com.dell:powerflex:%s",
		"10.0.0.1:443", "cluster-abc")
	sanitized := SanitizeLogMessage(sensitiveMsg)
	assert.NotContains(t, sanitized, "10.0.0.1")
	assert.NotContains(t, sanitized, "nqn.2014")
}

// TestIntegration_BatchOrchestrator tests batching nodes.
func TestIntegration_BatchOrchestrator(t *testing.T) {
	nodes := []string{"node-1", "node-2", "node-3", "node-4", "node-5", "node-6"}
	bo := NewBatchOrchestrator(3)
	batches := bo.CreateBatches(nodes)

	assert.Len(t, batches, 2)
	assert.Equal(t, []string{"node-1", "node-2", "node-3"}, batches[0])
	assert.Equal(t, []string{"node-4", "node-5", "node-6"}, batches[1])
}

// --- Driver-first and Job-first ordering integration tests ---

// TestIntegration_DriverFirst_NoJobEverRun verifies the annotation state when:
//  1. Driver starts on a labeled node and writes driver-status=pass (one-shot)
//  2. Preflight host-checks Job is NEVER run
//
// Expected: driver annotation is written, overall status shows "host-checks-pending".
func TestIntegration_DriverFirst_NoJobEverRun(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{MigrationLabel: "true"},
		},
	})

	annotator := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, annotator.WriteDriverAnnotations(context.Background(), true, ""))

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "pass", node.Annotations[AnnotationDriverStatus],
		"driver should write driver-status=pass")
	assert.Equal(t, string(FinalStatusHostChecksPending), node.Annotations[AnnotationStatus],
		"driver pass but no Job ran → host-checks-pending")
	assert.Empty(t, node.Annotations[AnnotationHostChecksStatus],
		"no Job ran, host-checks-status should be absent")

	// Verify PreflightCollector reads the state correctly: pending → gauge 0
	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))
	assert.Equal(t, float64(0), getGaugeValue(t, reg, "csm_migration_node_status"),
		"host-checks-pending should map to gauge 0 (pending)")
}

// TestIntegration_DriverFirst_JobRunsLater verifies the full lifecycle when:
//  1. Driver starts first on a labeled node, writes driver-status=pass (one-shot)
//  2. Preflight Job runs later, writes host-checks-status
//  3. Both sources combine to produce FinalStatus="ready"
func TestIntegration_DriverFirst_JobRunsLater(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{MigrationLabel: "true"},
		},
	})

	// Step 1: Driver writes pass annotations (one-shot)
	annotator := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, annotator.WriteDriverAnnotations(context.Background(), true, ""))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "pass", node.Annotations[AnnotationDriverStatus])
	assert.Equal(t, string(FinalStatusHostChecksPending), node.Annotations[AnnotationStatus],
		"driver pass but no Job yet → host-checks-pending")

	// Step 2: Preflight Job runs and writes host-checks
	sysPath := t.TempDir()
	for _, mod := range []string{"nvme_core", "nvme_fabrics", "nvme_tcp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(sysPath, mod), 0o755))
	}
	paramDir := filepath.Join(sysPath, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paramDir, "multipath"), []byte("Y\n"), 0o644))

	runner := NewPreflightRunner("worker-01")
	runner.Register(NewKernelModuleChecker(sysPath))
	runner.Register(NewMultipathChecker(sysPath))
	report := runner.Run(context.Background())
	assert.Equal(t, Pass, report.OverallStatus)

	writer := NewAnnotationWriter(cs)
	require.NoError(t, writer.Write(context.Background(), report))

	// Verify: Job wrote host-checks AND combined with existing driver-status → ready
	node, _ = cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus],
		"Job should write host-checks-status=pass")
	assert.Equal(t, "pass", node.Annotations[AnnotationDriverStatus],
		"driver's annotation preserved by Job")
	assert.Equal(t, string(FinalStatusReady), node.Annotations[AnnotationStatus],
		"host=pass + driver=pass → ready")

	// Verify PreflightCollector sees ready → gauge 1
	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))
	assert.Equal(t, float64(1), getGaugeValue(t, reg, "csm_migration_node_status"),
		"ready should map to gauge 1")
}

// TestIntegration_DriverFails_JobPassesLater verifies that when:
//  1. Driver starts, writes driver-status=fail
//  2. Job runs later and host-checks pass
//  3. Final status stays not-ready (driver failure dominates)
func TestIntegration_DriverFails_JobPassesLater(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{MigrationLabel: "true"},
		},
	})

	// Step 1: Driver startup fails
	annotator := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, annotator.WriteDriverAnnotations(context.Background(), false, "NVMe targets unreachable"))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "fail", node.Annotations[AnnotationDriverStatus])
	assert.Equal(t, string(FinalStatusNotReady), node.Annotations[AnnotationStatus])

	// Step 2: Job runs, host-checks pass
	writer := NewAnnotationWriter(cs)
	report := NodeReport{
		NodeName:      "worker-01",
		OverallStatus: Pass,
		Timestamp:     time.Now(),
		CheckResults:  []CheckResult{{CheckName: "kernel-modules", Status: Pass, Duration: time.Millisecond}},
	}
	require.NoError(t, writer.Write(context.Background(), report))

	node, _ = cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus])
	// driver=fail → not-ready regardless of host checks
	assert.Equal(t, string(FinalStatusNotReady), node.Annotations[AnnotationStatus],
		"host=pass but driver=fail → still not-ready")
}
