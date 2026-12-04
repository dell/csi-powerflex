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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

// nvmetcpPV returns a PV that simulates a genuinely migrated volume:
// - StorageClass is "vxflexos-sdc" (retained from original SDC provisioning)
// - nodeAffinity key has been patched to the NVMe/TCP key by the operator
// - value is "true" (operator sets this so the pod scheduler can place the pod)
// - AnnotationOriginalAffinityKey is present (set by operator before patching)
func nvmetcpPV(name string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				AnnotationOriginalAffinityKey: "csi-vxflexos.dellemc.com/sys-123",
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: "vxflexos-sdc",
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "csi-vxflexos.dellemc.com/sys-123-nvmetcp",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
						},
					},
				},
			},
		},
	}
}

// nvmetcpPVWithClaimRef returns a migration PV with a ClaimRef for end-to-end tests.
func nvmetcpPVWithClaimRef(name, pvcNamespace, pvcName string) *corev1.PersistentVolume {
	pv := nvmetcpPV(name)
	pv.Spec.ClaimRef = &corev1.ObjectReference{
		Namespace: pvcNamespace,
		Name:      pvcName,
	}
	return pv
}

// freshNVMePV returns a PV provisioned directly via an NVMe/TCP StorageClass —
// StorageClass is "vxflexos-nvmetcp", affinity key ends in "-nvmetcp", value
// is "true", and there is NO AnnotationOriginalAffinityKey. The operator never
// sets this label on fresh NVMe PVs — only on SDC PVs being migrated.
func freshNVMePV(name string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name}, // no label
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: "vxflexos-nvmetcp",
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "csi-vxflexos.dellemc.com/sys-123-nvmetcp",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{"true"},
								},
							},
						},
					},
				},
			},
		},
	}
}

// labeledNode is a helper that returns a Node with migration-preflight=true.
func labeledNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{MigrationLabel: "true"},
		},
	}
}

// --- IsMigrationVolume gate tests ---

func TestMigrationHook_IsMigrationVolume_True(t *testing.T) {
	cs := fake.NewSimpleClientset(nvmetcpPV("pv-migrated"), labeledNode("worker-01"))
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-migrated")
	require.NoError(t, err)
	assert.True(t, isMig)
}

func TestMigrationHook_IsMigrationVolume_False_NoTopologyKey(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-sdc"},
	}
	cs := fake.NewSimpleClientset(pv, labeledNode("worker-01"))
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-sdc")
	require.NoError(t, err)
	assert.False(t, isMig)
}

func TestMigrationHook_IsMigrationVolume_False_NoMigrationLabel(t *testing.T) {
	// No node in the cluster has migration-preflight=true → Gate 3 fails.
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"}, // no migration label
	}
	cs := fake.NewSimpleClientset(nvmetcpPV("pv-nvmetcp"), node)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-nvmetcp")
	require.NoError(t, err)
	assert.False(t, isMig, "NVMe/TCP PV without migration-window label must not trigger cutover events")
}

func TestMigrationHook_RefreshMigrationWindow(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	pv := nvmetcpPV("pv-refresh")
	_, err := cs.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = cs.CoreV1().Nodes().Create(context.Background(), labeledNode("worker-01"), metav1.CreateOptions{})
	require.NoError(t, err)

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-refresh")
	require.NoError(t, err)
	assert.False(t, isMig, "the cached migration window should remain closed until refreshed")

	hook.RefreshMigrationWindow(context.Background())

	isMig, err = hook.IsMigrationVolume(context.Background(), "pv-refresh")
	require.NoError(t, err)
	assert.True(t, isMig, "refresh should observe the newly labeled node")
}

func TestMigrationHook_IsMigrationVolume_True_LabelOnDifferentNode(t *testing.T) {
	// Regression test for the NodeUnpublish CutoverStarted bug:
	// NodeUnpublish runs on worker-2 (SDC node, no label).
	// worker-1 (NVMe destination node) has migration-preflight=true.
	// Gate 3 must pass because ANY node in the cluster has the label —
	// checking only the current node (worker-2) was the original bug.
	sdcNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-2"}, // SDC node — no label
	}
	nvmeNode := labeledNode("worker-1") // NVMe destination node — has label
	cs := fake.NewSimpleClientset(nvmetcpPV("pv-mig"), sdcNode, nvmeNode)

	// Hook is initialised with the SDC node name (as NodeUnpublish would do).
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-2")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-mig")
	require.NoError(t, err)
	assert.True(t, isMig,
		"Gate 3 must pass when ANY node has migration-preflight=true, not just the current node")
}

func TestMigrationHook_IsMigrationVolume_False(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-normal"},
	}
	cs := fake.NewSimpleClientset(pv, labeledNode("worker-01"))
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-normal")
	require.NoError(t, err)
	assert.False(t, isMig)
}

func TestMigrationHook_IsMigrationVolume_False_NoOriginalAffinityAnnotation(t *testing.T) {
	// Gate 2: freshly provisioned NVMe/TCP PV — no original-affinity annotation.
	cs := fake.NewSimpleClientset(freshNVMePV("pv-fresh"), labeledNode("worker-01"))
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.IsMigrationVolume(context.Background(), "pv-fresh")
	require.NoError(t, err)
	assert.False(t, isMig, "freshly provisioned NVMe/TCP PV without original-affinity annotation must not trigger cutover events")
}

func TestMigrationHook_IsMigrationVolume_PVNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	_, err := hook.IsMigrationVolume(context.Background(), "pv-nonexistent")
	require.Error(t, err)
}

// --- OnNodeUnpublish: stamps T1, emits CutoverStarted ---

func TestMigrationHook_OnNodeUnpublish_StampsT1AndEmitsCutoverStarted(t *testing.T) {
	pv := nvmetcpPV("pv-mig")
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-sdc")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	hook.OnNodeUnpublish(context.Background(), "pv-mig", pvcRef)

	// CutoverStarted event must be emitted.
	event := <-rec.Events
	assert.Contains(t, event, EventCutoverStarted)

	// AnnotationCutoverStartTimestamp must be stamped on the PV.
	updated, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-mig", metav1.GetOptions{})
	require.NoError(t, err)
	ts := updated.Annotations[AnnotationCutoverStartTimestamp]
	assert.NotEmpty(t, ts, "cutover-start timestamp annotation must be stamped")
	_, parseErr := time.Parse(time.RFC3339Nano, ts)
	assert.NoError(t, parseErr, "timestamp must be valid RFC3339Nano")
}

// TestMigrationHook_OnNodeUnpublish_IdempotentRetry verifies that a kubelet
// retry of NodeUnpublishVolume does not overwrite T1 or re-emit CutoverStarted.
func TestMigrationHook_OnNodeUnpublish_IdempotentRetry(t *testing.T) {
	pv := nvmetcpPV("pv-mig")
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-sdc")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")

	// First call — should stamp T1 and emit CutoverStarted.
	hook.OnNodeUnpublish(context.Background(), "pv-mig", pvcRef)
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverStarted)
	first, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-mig", metav1.GetOptions{})
	require.NoError(t, err)
	t1 := first.Annotations[AnnotationCutoverStartTimestamp]
	require.NotEmpty(t, t1)

	// Second call — kubelet retry; T1 must not change, no new event.
	hook.OnNodeUnpublish(context.Background(), "pv-mig", pvcRef)
	select {
	case extra := <-rec.Events:
		t.Errorf("unexpected second event on retry: %s", extra)
	default:
	}
	second, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-mig", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, t1, second.Annotations[AnnotationCutoverStartTimestamp],
		"T1 must not be overwritten on kubelet retry")
}

func TestMigrationHook_OnNodeUnpublish_NilSafe(_ *testing.T) {
	var hook *MigrationHook
	// Must not panic.
	hook.OnNodeUnpublish(context.Background(), "pv-mig", CreatePVCReference("ns", "pvc", ""))
}

func TestMigrationHook_OnNodeUnpublish_EmptyPVName(t *testing.T) {
	cs := fake.NewSimpleClientset()
	rec := record.NewFakeRecorder(10)
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-01")
	// Must not panic and must not emit anything.
	hook.OnNodeUnpublish(context.Background(), "", CreatePVCReference("ns", "pvc", ""))
	assert.Empty(t, rec.Events)
}

// --- OnNodePublishComplete: reads T1, computes downtime, emits events ---

func TestMigrationHook_OnNodePublishComplete_HappyPath_RecordsDowntime(t *testing.T) {
	// Stamp T1 on the PV (simulating what NodeUnpublish did on the SDC node).
	t1 := time.Now().UTC().Add(-15 * time.Second) // simulate 15s downtime
	pv := nvmetcpPV("pv-mig")
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	pv.Annotations[AnnotationCutoverStartTimestamp] = t1.Format(time.RFC3339Nano)
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	reg := prometheus.NewRegistry()
	hook := NewMigrationHook(cs, rec, reg, "worker-nvme")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	podRef := CreatePodReference("default", "pod-app", "")
	hook.OnNodePublishComplete(context.Background(), "pv-mig", pvcRef, podRef, "sys-123")

	// CutoverCompleted event.
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverCompleted)
	// PostValidationPassed event.
	event2 := <-rec.Events
	assert.Contains(t, event2, EventPostValidationPassed)

	// csm_migration_workload_downtime_seconds must have one observation ≥ 15s
	// for system_id=sys-123 (the pre-init entry with system_id="" is separate).
	families, err := reg.Gather()
	require.NoError(t, err)
	found := false
	for _, fam := range families {
		if fam.GetName() != "csm_migration_workload_downtime_seconds" {
			continue
		}
		for _, metric := range fam.GetMetric() {
			labels := make(map[string]string)
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["system_id"] == "sys-123" {
				found = true
				hist := metric.GetHistogram()
				assert.Equal(t, uint64(1), hist.GetSampleCount())
				assert.GreaterOrEqual(t, hist.GetSampleSum(), 14.0, "should record ~15s downtime")
			}
		}
	}
	assert.True(t, found, "workload downtime metric must be recorded for sys-123")

	// T1 annotation must be removed after recording.
	updated, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-mig", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, updated.Annotations[AnnotationCutoverStartTimestamp], "T1 annotation must be cleaned up")
}

func TestMigrationHook_OnNodePublishComplete_NoT1_EmitsWarning(t *testing.T) {
	// No AnnotationCutoverStartTimestamp — node crash / forced detach scenario.
	pv := nvmetcpPV("pv-mig") // no T1 annotation
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	reg := prometheus.NewRegistry()
	hook := NewMigrationHook(cs, rec, reg, "worker-nvme")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	podRef := CreatePodReference("default", "pod-app", "")
	hook.OnNodePublishComplete(context.Background(), "pv-mig", pvcRef, podRef, "sys-123")

	// CutoverCompleted must still be emitted.
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverCompleted)
	// PostValidationPassed must still be emitted.
	event2 := <-rec.Events
	assert.Contains(t, event2, EventPostValidationPassed)
	// DowntimeNotMeasurable warning on PVC — not PostValidationFailed.
	event3 := <-rec.Events
	assert.Contains(t, event3, "Warning")
	assert.Contains(t, event3, EventDowntimeNotMeasurable)
	assert.Contains(t, event3, "without prior CutoverStarted")

	// No real observation must be recorded — only the pre-init entry (system_id="") exists.
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() != "csm_migration_workload_downtime_seconds" {
			continue
		}
		for _, metric := range fam.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "system_id" && l.GetValue() != "" {
					assert.Fail(t, "no downtime observation should be recorded when T1 is absent",
						"unexpected system_id=%s", l.GetValue())
				}
			}
		}
	}
}

func TestMigrationHook_OnNodePublishComplete_StaleT1_EmitsWarning(t *testing.T) {
	// T1 is older than staleCutoverThreshold — treat as stale, no metric.
	staleT1 := time.Now().UTC().Add(-(staleCutoverThreshold + 10*time.Minute))
	pv := nvmetcpPV("pv-mig")
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	pv.Annotations[AnnotationCutoverStartTimestamp] = staleT1.Format(time.RFC3339Nano)
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	reg := prometheus.NewRegistry()
	hook := NewMigrationHook(cs, rec, reg, "worker-nvme")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	podRef := CreatePodReference("default", "pod-app", "")
	hook.OnNodePublishComplete(context.Background(), "pv-mig", pvcRef, podRef, "sys-123")

	// CutoverCompleted + PostValidationPassed still emitted.
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverCompleted)
	event2 := <-rec.Events
	assert.Contains(t, event2, EventPostValidationPassed)
	// DowntimeNotMeasurable warning on PVC — not PostValidationFailed.
	event3 := <-rec.Events
	assert.Contains(t, event3, "Warning")
	assert.Contains(t, event3, EventDowntimeNotMeasurable)
	assert.Contains(t, event3, "stale")

	// No real observation must be recorded — only the pre-init entry (system_id="") exists.
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() != "csm_migration_workload_downtime_seconds" {
			continue
		}
		for _, metric := range fam.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "system_id" && l.GetValue() != "" {
					assert.Fail(t, "no downtime observation should be recorded for stale T1",
						"unexpected system_id=%s", l.GetValue())
				}
			}
		}
	}
}

// --- OnNodePublishFailed ---

func TestMigrationHook_EmitsFailureEvent(t *testing.T) {
	rec := record.NewFakeRecorder(10)
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-01")

	pod := CreatePodReference("default", "app-1", "")
	hook.OnNodePublishFailed("pv-mig-fail", pod, "volume not accessible after cutover")

	event := <-rec.Events
	assert.Contains(t, event, EventPostValidationFailed)
	assert.Contains(t, event, "Warning")
}

// --- Nil / empty safety ---

func TestMigrationHook_NilSafe(t *testing.T) {
	var hook *MigrationHook
	isMig, err := hook.NodePublishMigrationCheck(context.Background(), "pv-1")
	require.NoError(t, err)
	assert.False(t, isMig, "nil hook should return false safely")
}

func TestMigrationHook_EmptyPVName(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	isMig, err := hook.NodePublishMigrationCheck(context.Background(), "")
	require.NoError(t, err)
	assert.False(t, isMig, "empty PV name should return false")
}

// --- PVCRefFromPV ---

func TestMigrationHook_PVCRefFromPV_BoundPV(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-bound"},
		Spec: corev1.PersistentVolumeSpec{
			ClaimRef: &corev1.ObjectReference{
				Namespace: "default",
				Name:      "pvc-migrate",
			},
		},
	}
	cs := fake.NewSimpleClientset(pv)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	ns, name, _ := hook.PVCRefFromPV(context.Background(), "pv-bound")
	assert.Equal(t, "default", ns)
	assert.Equal(t, "pvc-migrate", name)
}

func TestMigrationHook_PVCRefFromPV_UnboundPV(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-unbound"},
	}
	cs := fake.NewSimpleClientset(pv)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	ns, name, _ := hook.PVCRefFromPV(context.Background(), "pv-unbound")
	assert.Equal(t, "", ns)
	assert.Equal(t, "", name)
}

func TestMigrationHook_PVCRefFromPV_PVNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	ns, name, _ := hook.PVCRefFromPV(context.Background(), "pv-nonexistent")
	assert.Equal(t, "", ns)
	assert.Equal(t, "", name)
}

func TestMigrationHook_PVCRefFromPV_NilHook(t *testing.T) {
	var hook *MigrationHook
	ns, name, _ := hook.PVCRefFromPV(context.Background(), "pv-any")
	assert.Equal(t, "", ns)
	assert.Equal(t, "", name)
}

func TestMigrationHook_PVCRefFromPV_EmptyPVName(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")

	ns, name, _ := hook.PVCRefFromPV(context.Background(), "")
	assert.Equal(t, "", ns)
	assert.Equal(t, "", name)
}

// --- End-to-end: NodeUnpublish stamps T1 → NodePublishComplete reads T1 ---

func TestMigrationHook_E2E_UnpublishToPublish_RecordsRealDowntime(t *testing.T) {
	pv := nvmetcpPVWithClaimRef("pv-e2e", "default", "pvc-e2e")
	cs := fake.NewSimpleClientset(pv, labeledNode("worker-sdc"))
	rec := record.NewFakeRecorder(20)
	reg := prometheus.NewRegistry()

	// SDC node hook (NodeUnpublish). Both hooks share the same registry to
	// avoid duplicate metric registration (in production each node pod has its
	// own process and registry; in tests we reuse one).
	sdcHook := NewMigrationHook(cs, rec, reg, "worker-sdc")
	pvcRef := CreatePVCReference("default", "pvc-e2e", "")
	sdcHook.OnNodeUnpublish(context.Background(), "pv-e2e", pvcRef)

	// Verify T1 stamped.
	pvAfterUnpublish, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-e2e", metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotEmpty(t, pvAfterUnpublish.Annotations[AnnotationCutoverStartTimestamp])

	// Simulate scheduling + NodeStage delay.
	time.Sleep(20 * time.Millisecond)

	// NVMe node hook (NodePublishComplete) — reuses the same registry to avoid
	// duplicate metric registration in the test process.
	nvmeHook := &MigrationHook{
		clientset: cs,
		emitter:   NewMigrationEventEmitter(rec, nil),
		metrics:   sdcHook.metrics, // shared metrics — avoids duplicate registration
		nodeName:  "worker-nvme",
	}
	podRef := CreatePodReference("default", "pod-app", "")
	nvmeHook.OnNodePublishComplete(context.Background(), "pv-e2e", pvcRef, podRef, "sys-123")

	// Drain events: CutoverStarted (from Unpublish) + CutoverCompleted + PostValidationPassed (from PublishComplete).
	events := []string{}
	for i := 0; i < 3; i++ {
		select {
		case e := <-rec.Events:
			events = append(events, e)
		default:
		}
	}
	assert.Len(t, events, 3, "expected CutoverStarted + CutoverCompleted + PostValidationPassed")

	// Metric must be recorded with a positive duration.
	families, err := reg.Gather()
	require.NoError(t, err)
	found := false
	for _, fam := range families {
		if fam.GetName() == "csm_migration_workload_downtime_seconds" {
			found = true
			hist := fam.GetMetric()[0].GetHistogram()
			assert.Equal(t, uint64(1), hist.GetSampleCount())
			assert.Greater(t, hist.GetSampleSum(), 0.0, "downtime must be positive")
		}
	}
	assert.True(t, found, "workload downtime metric must be recorded in E2E path")

	// T1 annotation must be cleaned up.
	pvFinal, err := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-e2e", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Empty(t, pvFinal.Annotations[AnnotationCutoverStartTimestamp], "T1 annotation must be removed after metric recording")
}

// --- NodeUnpublishMigrationCheck ---

// TestMigrationHook_NodeUnpublishMigrationCheck_NilHook verifies nil-safe behaviour.
func TestMigrationHook_NodeUnpublishMigrationCheck_NilHook(t *testing.T) {
	var hook *MigrationHook
	ok, err := hook.NodeUnpublishMigrationCheck(context.Background(), "pv-1")
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestMigrationHook_NodeUnpublishMigrationCheck_EmptyPVName verifies empty-pvname guard.
func TestMigrationHook_NodeUnpublishMigrationCheck_EmptyPVName(t *testing.T) {
	cs := fake.NewSimpleClientset()
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")
	ok, err := hook.NodeUnpublishMigrationCheck(context.Background(), "")
	require.NoError(t, err)
	assert.False(t, ok)
}

// TestMigrationHook_NodeUnpublishMigrationCheck_MigrationVolume verifies the happy path.
func TestMigrationHook_NodeUnpublishMigrationCheck_MigrationVolume(t *testing.T) {
	cs := fake.NewSimpleClientset(nvmetcpPV("pv-mig"), labeledNode("worker-01"))
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-01")
	ok, err := hook.NodeUnpublishMigrationCheck(context.Background(), "pv-mig")
	require.NoError(t, err)
	assert.True(t, ok)
}

// TestMigrationHook_OnNodePublishComplete_PVNotFound verifies that when the PV cannot be
// read during NodePublishComplete, a warning event is emitted and no metric is recorded.
func TestMigrationHook_OnNodePublishComplete_PVNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset() // empty — no PV
	rec := record.NewFakeRecorder(10)
	reg := prometheus.NewRegistry()
	hook := NewMigrationHook(cs, rec, reg, "worker-nvme")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	podRef := CreatePodReference("default", "pod-app", "")
	hook.OnNodePublishComplete(context.Background(), "pv-nonexistent", pvcRef, podRef, "sys-123")

	// CutoverCompleted + PostValidationPassed still emitted — the NVMe mount
	// itself succeeded; only downtime measurement failed.
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverCompleted)
	event2 := <-rec.Events
	assert.Contains(t, event2, EventPostValidationPassed)
	// DowntimeNotMeasurable warning (not PostValidationFailed) because the PV
	// could not be read for the T1 annotation. The cutover itself succeeded so
	// PostValidationFailed would be misleading to the operator.
	event3 := <-rec.Events
	assert.Contains(t, event3, EventDowntimeNotMeasurable)
	assert.Contains(t, event3, "could not read PV")
}

// TestMigrationHook_OnNodeUnpublish_StampFails_EmitsCutoverStartStampFailed verifies
// that when stampCutoverStart fails (PV not found), a CutoverStartStampFailed Warning
// event is emitted — NOT PostValidationFailed, which is reserved for failures on the
// destination NVMe node after mount succeeds.
func TestMigrationHook_OnNodeUnpublish_StampFails_EmitsCutoverStartStampFailed(t *testing.T) {
	cs := fake.NewSimpleClientset() // no PV — stamp will fail
	rec := record.NewFakeRecorder(10)
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-sdc")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	hook.OnNodeUnpublish(context.Background(), "pv-nonexistent", pvcRef)

	// CutoverStarted emitted before the stamp attempt.
	event1 := <-rec.Events
	assert.Contains(t, event1, EventCutoverStarted)
	// CutoverStartStampFailed emitted because stamp failed — not PostValidationFailed.
	event2 := <-rec.Events
	assert.Contains(t, event2, EventCutoverStartStampFailed)
	assert.NotContains(t, event2, EventPostValidationFailed)
	assert.Contains(t, event2, "failed to stamp cutover-start timestamp")
}

// TestMigrationHook_OnNodePublishComplete_InvalidT1_EmitsWarning verifies that an
// unparseable timestamp in the PV annotation triggers DowntimeNotMeasurable.
func TestMigrationHook_OnNodePublishComplete_InvalidT1_EmitsWarning(t *testing.T) {
	pv := nvmetcpPV("pv-mig")
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	pv.Annotations[AnnotationCutoverStartTimestamp] = "not-a-valid-timestamp"
	cs := fake.NewSimpleClientset(pv)
	rec := record.NewFakeRecorder(10)
	hook := NewMigrationHook(cs, rec, prometheus.NewRegistry(), "worker-nvme")

	pvcRef := CreatePVCReference("default", "pvc-mig", "")
	podRef := CreatePodReference("default", "pod-app", "")
	hook.OnNodePublishComplete(context.Background(), "pv-mig", pvcRef, podRef, "sys-123")

	// CutoverCompleted + PostValidationPassed.
	e1 := <-rec.Events
	assert.Contains(t, e1, EventCutoverCompleted)
	e2 := <-rec.Events
	assert.Contains(t, e2, EventPostValidationPassed)
	// DowntimeNotMeasurable because timestamp is invalid.
	e3 := <-rec.Events
	assert.Contains(t, e3, EventDowntimeNotMeasurable)
}

// TestMigrationHook_StampCutoverStart_FreshReturnsSentinel verifies that a fresh
// existing T1 (kubelet retry) causes stampCutoverStart to return errAlreadyStamped
// and NOT overwrite the original timestamp.
func TestMigrationHook_StampCutoverStart_FreshReturnsSentinel(t *testing.T) {
	pv := nvmetcpPV("pv-fresh")
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	freshT1 := time.Now().UTC().Format(time.RFC3339Nano)
	pv.Annotations[AnnotationCutoverStartTimestamp] = freshT1

	cs := fake.NewSimpleClientset(pv)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-sdc")

	err := hook.stampCutoverStart(context.Background(), "pv-fresh")
	assert.Equal(t, errAlreadyStamped, err, "fresh T1 should return errAlreadyStamped sentinel")

	// Original timestamp must be unchanged.
	got, getErr := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-fresh", metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, freshT1, got.Annotations[AnnotationCutoverStartTimestamp],
		"kubelet retry must NOT overwrite the original T1")
}

// TestMigrationHook_StampCutoverStart_StaleOverwrites verifies that a stale T1
// (older than staleCutoverThreshold) is overwritten by stampCutoverStart so that
// a resumed migration after rollback or partial completion can be measured accurately.
// ER FR-4.3: resume from partial completion.
func TestMigrationHook_StampCutoverStart_StaleOverwrites(t *testing.T) {
	pv := nvmetcpPV("pv-stale")
	if pv.Annotations == nil {
		pv.Annotations = make(map[string]string)
	}
	// Stamp a T1 that is well beyond the stale threshold.
	staleT1 := time.Now().Add(-(staleCutoverThreshold + 10*time.Minute)).UTC().Format(time.RFC3339Nano)
	pv.Annotations[AnnotationCutoverStartTimestamp] = staleT1

	cs := fake.NewSimpleClientset(pv)
	hook := NewMigrationHook(cs, record.NewFakeRecorder(10), prometheus.NewRegistry(), "worker-sdc")

	err := hook.stampCutoverStart(context.Background(), "pv-stale")
	assert.NoError(t, err, "stale T1 should be overwritten — no error expected")

	// PV must now carry a fresh timestamp (different from the stale one).
	got, getErr := cs.CoreV1().PersistentVolumes().Get(context.Background(), "pv-stale", metav1.GetOptions{})
	require.NoError(t, getErr)
	newT1 := got.Annotations[AnnotationCutoverStartTimestamp]
	assert.NotEqual(t, staleT1, newT1, "stale T1 must have been overwritten with a fresh timestamp")
	assert.NotEmpty(t, newT1, "new T1 must be present")
	// New timestamp must parse and be recent.
	parsed, parseErr := time.Parse(time.RFC3339Nano, newT1)
	require.NoError(t, parseErr)
	assert.WithinDuration(t, time.Now(), parsed, 5*time.Second, "new T1 must be close to now")
}
