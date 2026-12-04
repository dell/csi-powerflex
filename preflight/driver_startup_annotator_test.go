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

// nodeWithLabels creates a fake Node with the given labels (no annotations).
func nodeWithLabels(name string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}
}

// --- HasMigrationLabel ---

func TestHasMigrationLabel_LabelPresent(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithLabels("worker-01", map[string]string{
		MigrationLabel: "true",
	}))
	a := NewDriverStartupAnnotator(cs, "worker-01")
	labeled, err := a.HasMigrationLabel(context.Background())
	require.NoError(t, err)
	assert.True(t, labeled, "node with migration-preflight=true should return true")
}

func TestHasMigrationLabel_LabelAbsent(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithLabels("worker-01", nil))
	a := NewDriverStartupAnnotator(cs, "worker-01")
	labeled, err := a.HasMigrationLabel(context.Background())
	require.NoError(t, err)
	assert.False(t, labeled, "node without migration label should return false")
}

func TestHasMigrationLabel_LabelWrongValue(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithLabels("worker-01", map[string]string{
		MigrationLabel: "false",
	}))
	a := NewDriverStartupAnnotator(cs, "worker-01")
	labeled, err := a.HasMigrationLabel(context.Background())
	require.NoError(t, err)
	assert.False(t, labeled, "migration-preflight=false should not be treated as labeled")
}

func TestHasMigrationLabel_NodeNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset() // empty — node does not exist
	a := NewDriverStartupAnnotator(cs, "missing-node")
	_, err := a.HasMigrationLabel(context.Background())
	require.Error(t, err, "missing node should return an error")
}

// --- WriteDriverAnnotations ---

func TestWriteDriverAnnotations_Pass(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.WriteDriverAnnotations(context.Background(), true, ""))

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "pass", node.Annotations[AnnotationDriverStatus])
	assert.NotEmpty(t, node.Annotations[AnnotationDriverTimestamp])
	// Reason annotation must be absent on pass
	_, hasReason := node.Annotations[AnnotationDriverReason]
	assert.False(t, hasReason, "AnnotationDriverReason should be absent on pass")
	// No host annotation → host-checks-pending
	assert.Equal(t, string(FinalStatusHostChecksPending), node.Annotations[AnnotationStatus])
}

func TestWriteDriverAnnotations_Fail(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.WriteDriverAnnotations(context.Background(), false, "NVMe targets unreachable"))

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "fail", node.Annotations[AnnotationDriverStatus])
	assert.Equal(t, "NVMe targets unreachable", node.Annotations[AnnotationDriverReason])
	assert.Equal(t, string(FinalStatusNotReady), node.Annotations[AnnotationStatus])
}

func TestWriteDriverAnnotations_ClearsReasonOnRecovery(t *testing.T) {
	// First write: failure with reason
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "worker-01",
			Annotations: map[string]string{AnnotationDriverReason: "previous failure"},
		},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.WriteDriverAnnotations(context.Background(), true, ""))

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "pass", node.Annotations[AnnotationDriverStatus])
	_, hasReason := node.Annotations[AnnotationDriverReason]
	assert.False(t, hasReason, "reason should be cleared when driver recovers to pass")
}

func TestWriteDriverAnnotations_CombinesWithHostPass(t *testing.T) {
	// Pre-existing host pass annotation — combined result should be "ready"
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "worker-01",
			Annotations: map[string]string{AnnotationHostChecksStatus: "pass"},
		},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.WriteDriverAnnotations(context.Background(), true, ""))

	node, _ := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	assert.Equal(t, string(FinalStatusReady), node.Annotations[AnnotationStatus],
		"host=pass + driver=pass → ready")
}

func TestWriteDriverAnnotations_NodeNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset()
	a := NewDriverStartupAnnotator(cs, "ghost-node")
	err := a.WriteDriverAnnotations(context.Background(), true, "")
	require.Error(t, err, "should return error when node does not exist")
}

// --- ClearStaleAnnotations ---

func TestClearStaleAnnotations_RemovesDriverAnnotations(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker-01",
			Annotations: map[string]string{
				AnnotationDriverStatus:    "pass",
				AnnotationDriverTimestamp: "2026-01-01T00:00:00Z",
				AnnotationDriverReason:    "some-reason",
				AnnotationStatus:          string(FinalStatusReady),
				// Job annotation must be preserved
				AnnotationHostChecksStatus: "pass",
			},
		},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.ClearStaleAnnotations(context.Background()))

	node, err := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, err)
	_, hasDriver := node.Annotations[AnnotationDriverStatus]
	assert.False(t, hasDriver, "AnnotationDriverStatus must be removed")
	_, hasTimestamp := node.Annotations[AnnotationDriverTimestamp]
	assert.False(t, hasTimestamp, "AnnotationDriverTimestamp must be removed")
	_, hasReason := node.Annotations[AnnotationDriverReason]
	assert.False(t, hasReason, "AnnotationDriverReason must be removed")
	_, hasFinal := node.Annotations[AnnotationStatus]
	assert.False(t, hasFinal, "AnnotationStatus must be removed")
	// Job annotation must NOT be touched
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus],
		"Job-owned host-checks annotation must be preserved")
}

func TestClearStaleAnnotations_NoAnnotations(t *testing.T) {
	// Node has no annotations — should not error
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})
	a := NewDriverStartupAnnotator(cs, "worker-01")
	require.NoError(t, a.ClearStaleAnnotations(context.Background()))
}

func TestClearStaleAnnotations_NodeNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset()
	a := NewDriverStartupAnnotator(cs, "ghost-node")
	// Should return error (not IsNotFound — node was never created)
	err := a.ClearStaleAnnotations(context.Background())
	require.Error(t, err)
}
