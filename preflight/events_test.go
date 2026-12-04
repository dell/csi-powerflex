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
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

func newFakeRecorder() *record.FakeRecorder {
	return record.NewFakeRecorder(10)
}

func TestPreflightEventName_LongNodeIsBoundedAndUnique(t *testing.T) {
	nodeName := strings.Repeat("n", 253)
	name := preflightEventName(nodeName, EventPreflightStarted)

	assert.LessOrEqual(t, len(name), maxEventNameLen)
	assert.Contains(t, name, EventPreflightStarted)
	assert.NotEqual(t, name, preflightEventName(nodeName, EventPreflightFailed))
}

func TestDriverNamespace_UsesConfiguredNamespace(t *testing.T) {
	t.Setenv("X_CSI_DRIVER_NAMESPACE", "vxflexos")
	assert.Equal(t, "vxflexos", driverNamespace())
}

func TestDriverNamespace_DefaultsWhenUnset(t *testing.T) {
	t.Setenv("X_CSI_DRIVER_NAMESPACE", "")
	assert.Equal(t, "default", driverNamespace())
}

func TestMigrationEventEmitter_PreflightStarted(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(context.Background(), "worker-01", EventPreflightStarted, corev1.EventTypeNormal, "Preflight validation started")
	require.NoError(t, err)

	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1)
	assert.Contains(t, events.Items[0].Reason, EventPreflightStarted)
	assert.Equal(t, corev1.EventTypeNormal, events.Items[0].Type)
}

func TestMigrationEventEmitter_PreflightPassed(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(context.Background(), "worker-01", EventPreflightPassed, corev1.EventTypeNormal, "all checks passed")
	require.NoError(t, err)

	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1)
	assert.Contains(t, events.Items[0].Reason, EventPreflightPassed)
	assert.Equal(t, corev1.EventTypeNormal, events.Items[0].Type)
}

func TestMigrationEventEmitter_PreflightFailed(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(context.Background(), "worker-01", EventPreflightFailed, corev1.EventTypeWarning, "kernel-modules missing")
	require.NoError(t, err)

	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1)
	assert.Contains(t, events.Items[0].Reason, EventPreflightFailed)
	assert.Equal(t, corev1.EventTypeWarning, events.Items[0].Type)
}

func TestMigrationEventEmitter_CutoverStarted(t *testing.T) {
	rec := newFakeRecorder()
	emitter := NewMigrationEventEmitter(rec, nil)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"}}

	emitter.EmitCutoverStarted(pvc)

	event := <-rec.Events
	assert.Contains(t, event, EventCutoverStarted)
}

func TestMigrationEventEmitter_CutoverCompleted(t *testing.T) {
	rec := newFakeRecorder()
	emitter := NewMigrationEventEmitter(rec, nil)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"}}

	emitter.EmitCutoverCompleted(pvc)

	event := <-rec.Events
	assert.Contains(t, event, EventCutoverCompleted)
}

func TestMigrationEventEmitter_PostValidationPassed(t *testing.T) {
	rec := newFakeRecorder()
	emitter := NewMigrationEventEmitter(rec, nil)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod"}}

	emitter.EmitPostValidationPassed(pod)

	event := <-rec.Events
	assert.Contains(t, event, EventPostValidationPassed)
}

func TestMigrationEventEmitter_PostValidationFailed(t *testing.T) {
	rec := newFakeRecorder()
	emitter := NewMigrationEventEmitter(rec, nil)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod"}}

	emitter.EmitPostValidationFailed(pod, "volume not accessible")

	event := <-rec.Events
	assert.Contains(t, event, EventPostValidationFailed)
	assert.Contains(t, event, "Warning")
}

// TestEmitPreflightEvent_Passed verifies that a PreflightPassed Event is
// written synchronously to the Kubernetes API so it survives a short-lived worker
// process that exits immediately after returning.
func TestEmitPreflightEvent_Passed(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(
		context.Background(),
		"worker-01",
		EventPreflightPassed,
		corev1.EventTypeNormal,
		"All 3 preflight checks passed",
	)
	require.NoError(t, err)

	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1)
	ev := events.Items[0]
	assert.Equal(t, EventPreflightPassed, ev.Reason)
	assert.Equal(t, corev1.EventTypeNormal, ev.Type)
	assert.Equal(t, "All 3 preflight checks passed", ev.Message)
	assert.Equal(t, "worker-01", ev.InvolvedObject.Name)
	assert.Equal(t, "Node", ev.InvolvedObject.Kind)
}

// TestEmitPreflightEvent_Failed verifies that a PreflightFailed Warning Event
// is persisted synchronously via the Kubernetes API.
func TestEmitPreflightEvent_Failed(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(
		context.Background(),
		"worker-fail",
		EventPreflightFailed,
		corev1.EventTypeWarning,
		"Preflight failed: [kernel-modules]",
	)
	require.NoError(t, err)

	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1)
	ev := events.Items[0]
	assert.Equal(t, EventPreflightFailed, ev.Reason)
	assert.Equal(t, corev1.EventTypeWarning, ev.Type)
	assert.Equal(t, "worker-fail", ev.InvolvedObject.Name)
}

// TestEmitPreflightEvent_NilClientset verifies the error path when no
// clientset was provided (e.g. caller passes nil intentionally).
func TestEmitPreflightEvent_NilClientset(t *testing.T) {
	emitter := NewMigrationEventEmitter(nil, nil)
	err := emitter.EmitPreflightEvent(
		context.Background(),
		"worker-01",
		EventPreflightPassed,
		corev1.EventTypeNormal,
		"all checks passed",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "clientset is nil")
}

// TestRunPreflight_AllPass_TerminalEventPersisted is a regression test for the
// broadcaster-shutdown race: it verifies that after RunPreflight returns, the
// PreflightPassed Event is present in the fake API server — proving that the
// terminal event is delivered synchronously and not dropped.
func TestRunPreflight_AllPass_TerminalEventPersisted(t *testing.T) {
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics", "nvme_tcp"})
	paramDir := sysPath + "/nvme_core/parameters"
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(paramDir+"/multipath", []byte("Y\n"), 0o644))
	osPath := makeFakeOSRelease(t, "ID=rhel\nVERSION_ID=\"9.0\"\n")
	overridePreflightPaths(t, sysPath, osPath)

	origPackageChecker := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPackageChecker })

	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-01"}},
	)

	err := RunPreflight(context.Background(), "worker-01", cs)
	require.NoError(t, err)

	// The terminal PreflightPassed event MUST be present immediately after
	// RunPreflight returns, with no sleep or polling required.
	events, listErr := cs.CoreV1().Events("default").List(
		context.Background(),
		metav1.ListOptions{FieldSelector: "reason=PreflightPassed"},
	)
	require.NoError(t, listErr)
	require.NotEmpty(t, events.Items, "PreflightPassed event must be persisted synchronously")
	assert.Equal(t, "worker-01", events.Items[0].InvolvedObject.Name)
}

// TestEmitPreflightEvent_UsesDefaultNamespaceForNodeEvents verifies that Node
// events are always stored in "default", even when X_CSI_DRIVER_NAMESPACE is
// set to a different value. This prevents the OpenShift validation error:
//
//	involvedObject.namespace: Invalid value: "": does not match event.namespace
//
// Nodes are cluster-scoped resources, so their involvedObject.namespace is "".
// Kubernetes requires event.namespace to equal involvedObject.namespace, and
// uses "default" as the conventional namespace for cluster-scoped object events.
func TestEmitPreflightEvent_UsesDefaultNamespaceForNodeEvents(t *testing.T) {
	t.Setenv("X_CSI_DRIVER_NAMESPACE", "vxflexos")

	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	err := emitter.EmitPreflightEvent(context.Background(), "worker-01", EventPreflightPassed, corev1.EventTypeNormal, "all checks passed")
	require.NoError(t, err)

	// Event must land in "default", not in the driver namespace "vxflexos".
	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1, "Node event must be stored in 'default' namespace")

	// Confirm nothing landed in the driver namespace.
	driverNsEvents, listErr2 := cs.CoreV1().Events("vxflexos").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr2)
	assert.Empty(t, driverNsEvents.Items, "Node event must NOT be stored in the driver namespace")
}

// TestEmitPreflightEvent_Rerun verifies that a second call with the same
// nodeName+reason (i.e. a re-run of the preflight Job) does NOT return an error
// and instead patches the existing event's count and lastTimestamp. This is the
// regression test for the "already exists" WARNING seen on repeated runs.
func TestEmitPreflightEvent_Rerun(t *testing.T) {
	cs := fake.NewSimpleClientset()
	emitter := NewMigrationEventEmitter(nil, cs)

	// First run — creates the event.
	err := emitter.EmitPreflightEvent(
		context.Background(),
		"worker-01",
		EventPreflightPassed,
		corev1.EventTypeNormal,
		"All 3 preflight checks passed",
	)
	require.NoError(t, err)

	// Second run — must not return an error; must patch the existing event.
	err = emitter.EmitPreflightEvent(
		context.Background(),
		"worker-01",
		EventPreflightPassed,
		corev1.EventTypeNormal,
		"All 3 preflight checks passed",
	)
	require.NoError(t, err, "re-run must not produce an AlreadyExists error")

	// Only one event object should exist (patched, not duplicated).
	// count is not incremented because the vxflexos-preflight ServiceAccount
	// does not have get permission on events; the patch updates lastTimestamp
	// and message only, which does not require a prior Get.
	events, listErr := cs.CoreV1().Events("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	require.Len(t, events.Items, 1, "re-run must patch, not create a second event")
	assert.Equal(t, EventPreflightPassed, events.Items[0].Reason)
}
