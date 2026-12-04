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

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func nodeWithAnnotations(name string, annotations map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: annotations,
		},
	}
}

func TestPreflightCollector_ReadsStatusAnnotation(t *testing.T) {
	// Gauge is now computed from raw host+driver annotations, not AnnotationStatus.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "1.500",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	err := pc.Collect(context.Background())
	require.NoError(t, err)

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeValue, "both pass should map to 1")
}

// TestPreflightCollector_InterleaveRace verifies that the gauge reflects the
// true combined state even when AnnotationStatus was left stale by a write-
// interleave (Job wrote status=driver-pending before the driver wrote its
// annotation — AnnotationStatus stays at driver-pending but the gauge must
// show 1 because both raw annotations are now pass).
func TestPreflightCollector_InterleaveRace(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:           string(FinalStatusDriverPending), // stale — left by interleave
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass", // driver wrote its annotation after the Job
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeValue,
		"gauge must be 1 (ready) from raw annotations even when AnnotationStatus is stale")
}

func TestPreflightCollector_DuplicateRegistrationDoesNotPanic(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", nil))
	reg := prometheus.NewRegistry()

	assert.NotPanics(t, func() {
		_ = NewPreflightCollector(cs, "worker-01", reg)
		_ = NewPreflightCollector(cs, "worker-01", reg)
	})
}

func TestPreflightCollector_ReadsDurationAnnotation(t *testing.T) {
	// Duration is only observed when AnnotationTimestamp is present and new.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "2.750",
		AnnotationTimestamp:        "2026-01-01T12:00:00Z",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	err := pc.Collect(context.Background())
	require.NoError(t, err)

	histValue := getHistogramSampleSum(t, reg, "csm_migration_preflight_duration_seconds")
	assert.InDelta(t, 2.750, histValue, 0.001)
}

func TestPreflightCollector_DurationNotDoubleCounted(t *testing.T) {
	// Two Collect calls with the same timestamp must observe the duration only once.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "5.0",
		AnnotationTimestamp:        "2026-06-01T10:00:00Z",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))
	require.NoError(t, pc.Collect(context.Background())) // second tick — same timestamp

	histValue := getHistogramSampleSum(t, reg, "csm_migration_preflight_duration_seconds")
	assert.InDelta(t, 5.0, histValue, 0.001, "duration must be observed exactly once despite two Collect calls")
}

func TestPreflightCollector_MissingAnnotations(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", nil))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	err := pc.Collect(context.Background())
	require.NoError(t, err)

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(0), gaugeValue, "missing annotations should map to 0 = not-validated")
}

func TestPreflightCollector_OldAnnotationsStillValid(t *testing.T) {
	// Stale age is no longer penalized. Raw annotations are authoritative
	// until a new Job run or driver startup overwrites them.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "1.0",
		AnnotationTimestamp:        "2026-01-01T00:00:00Z", // very old timestamp
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	err := pc.Collect(context.Background())
	require.NoError(t, err)

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeValue, "raw annotations are authoritative regardless of age")
}

func TestPreflightCollector_FollowsCollectorPattern(t *testing.T) {
	// Node does not exist → Collect returns an error (API not-found).
	cs := fake.NewSimpleClientset()
	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)

	assert.Equal(t, "preflight-collector", pc.Name())
	// Collect propagates API errors so callers can log / alert on them.
	assert.Error(t, pc.Collect(context.Background()), "Collect must return error when node is missing")
	// Gauge falls back to 0 (unknown) when the node cannot be read.
	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(0), gaugeValue)
}

func TestPreflightCollector_FailStatusMapsTo2(t *testing.T) {
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationHostChecksStatus: "fail",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "0.5",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(2), gaugeValue, "host fail should map to 2")
}

func TestPreflightCollector_DriverPendingMapsTo0(t *testing.T) {
	// Job ran and passed host checks; driver not yet written annotations.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:           string(FinalStatusDriverPending),
		AnnotationHostChecksStatus: "pass",
		AnnotationDuration:         "1.0",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(0), gaugeValue, "driver-pending should map to 0")
}

func TestPreflightCollector_HostChecksPendingMapsTo0(t *testing.T) {
	// Driver started first, driver pass, Job not yet run.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:       string(FinalStatusHostChecksPending),
		AnnotationDriverStatus: "pass",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(0), gaugeValue, "host-checks-pending should map to 0")
}

func TestPreflightCollector_ReadyMapsTo1(t *testing.T) {
	// Both sources passed — DriverStartupAnnotator and Job both wrote pass.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:           string(FinalStatusReady),
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeValue, "ready should map to 1")
}

func TestPreflightCollector_NotReadyMapsTo2(t *testing.T) {
	// Either host or driver failed.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:           string(FinalStatusNotReady),
		AnnotationHostChecksStatus: "fail",
		AnnotationDriverStatus:     "pass",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(2), gaugeValue, "not-ready should map to 2")
}

func TestPreflightCollector_BackwardCompat_RawAnnotationsTakePrecedence(t *testing.T) {
	// Since the gauge is now computed from raw annotations (AnnotationHostChecksStatus +
	// AnnotationDriverStatus), a node that only has the legacy AnnotationStatus written
	// by an older version of the collector — but no raw counterparts — reports 0 (pending)
	// rather than 1. This is intentional: without the raw annotations the collector cannot
	// distinguish "both sides passed" from "neither side has run yet". Nodes written by the
	// current writer always carry both raw annotations alongside AnnotationStatus.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:   "pass", // legacy-only: raw annotations absent
		AnnotationDuration: "1.0",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(0), gaugeValue,
		"legacy AnnotationStatus without raw annotations maps to 0 (pending) — re-run preflight Job to refresh")
}

func TestPreflightCollector_BackwardCompat_RawAnnotationsPresent(t *testing.T) {
	// A node written by the current writer has both raw and combined annotations.
	// The gauge is driven by raw; the combined AnnotationStatus value is irrelevant.
	cs := fake.NewSimpleClientset(nodeWithAnnotations("worker-01", map[string]string{
		AnnotationStatus:           "pass", // legacy combined — ignored by new collector
		AnnotationHostChecksStatus: "pass",
		AnnotationDriverStatus:     "pass",
		AnnotationDuration:         "1.0",
	}))

	reg := prometheus.NewRegistry()
	pc := NewPreflightCollector(cs, "worker-01", reg)
	require.NoError(t, pc.Collect(context.Background()))

	gaugeValue := getGaugeValue(t, reg, "csm_migration_node_status")
	assert.Equal(t, float64(1), gaugeValue, "both raw pass → gauge 1")
}

// helper to extract gauge value from registry
func getGaugeValue(t *testing.T, reg *prometheus.Registry, metricName string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() == metricName {
			for _, m := range fam.GetMetric() {
				if m.GetGauge() != nil {
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	t.Fatalf("metric %s not found", metricName)
	return 0
}

// helper to extract histogram sample sum from registry
func getHistogramSampleSum(t *testing.T, reg *prometheus.Registry, metricName string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, fam := range families {
		if fam.GetName() == metricName {
			for _, m := range fam.GetMetric() {
				if m.GetHistogram() != nil {
					return m.GetHistogram().GetSampleSum()
				}
				if m.GetSummary() != nil {
					return m.GetSummary().GetSampleSum()
				}
			}
			// Check if it's a gauge-based histogram representation
			for _, m := range fam.GetMetric() {
				if m.GetUntyped() != nil {
					return m.GetUntyped().GetValue()
				}
			}
		}
	}
	// Try matching with _sum suffix for histogram families
	sumName := metricName
	for _, fam := range families {
		if fam.GetName() == sumName {
			for _, m := range fam.GetMetric() {
				return getMetricValue(m)
			}
		}
	}
	t.Fatalf("histogram metric %s not found", metricName)
	return 0
}

func getMetricValue(m *dto.Metric) float64 {
	if m.GetGauge() != nil {
		return m.GetGauge().GetValue()
	}
	if m.GetCounter() != nil {
		return m.GetCounter().GetValue()
	}
	if m.GetUntyped() != nil {
		return m.GetUntyped().GetValue()
	}
	return 0
}
