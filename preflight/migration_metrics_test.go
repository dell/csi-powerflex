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
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationMetrics_WorkloadDowntimeRecords(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMigrationMetrics(reg, "worker-01")

	m.ObserveDowntime("worker-01", "sys-123", 15.5)

	families, err := reg.Gather()
	require.NoError(t, err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "csm_migration_workload_downtime_seconds" {
			found = true
			require.NotEmpty(t, fam.GetMetric())
			// Find the metric with sys-123 (not the pre-init empty system_id entry).
			for _, metric := range fam.GetMetric() {
				labels := make(map[string]string)
				for _, l := range metric.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["system_id"] == "sys-123" {
					hist := metric.GetHistogram()
					require.NotNil(t, hist)
					assert.Equal(t, uint64(1), hist.GetSampleCount())
					assert.InDelta(t, 15.5, hist.GetSampleSum(), 0.001)
				}
			}
		}
	}
	assert.True(t, found, "workload downtime metric should be registered")
}

func TestMigrationMetrics_CorrectLabels(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMigrationMetrics(reg, "worker-02")

	m.ObserveDowntime("worker-02", "sys-456", 10.0)

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, fam := range families {
		if fam.GetName() == "csm_migration_workload_downtime_seconds" {
			for _, metric := range fam.GetMetric() {
				labels := make(map[string]string)
				for _, l := range metric.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				if labels["system_id"] == "sys-456" {
					assert.Equal(t, "worker-02", labels["node_name"])
					assert.Equal(t, "sys-456", labels["system_id"])
				}
			}
		}
	}
}

// TestMigrationMetrics_PreInitializedAtStartup verifies that
// csm_migration_workload_downtime_seconds appears in /metrics output
// immediately at driver startup — before any migration completes —
// so dashboards and alerts see it with zero observations rather than
// it being absent entirely.
func TestMigrationMetrics_PreInitializedAtStartup(t *testing.T) {
	reg := prometheus.NewRegistry()
	_ = NewMigrationMetrics(reg, "worker-01") // no ObserveDowntime called

	families, err := reg.Gather()
	require.NoError(t, err)

	found := false
	for _, fam := range families {
		if fam.GetName() == "csm_migration_workload_downtime_seconds" {
			found = true
			require.NotEmpty(t, fam.GetMetric(), "metric must be pre-initialized even with zero observations")
			// Pre-init entry has node_name=worker-01, system_id="" with count=0.
			metric := fam.GetMetric()[0]
			labels := make(map[string]string)
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			assert.Equal(t, "worker-01", labels["node_name"])
			assert.Equal(t, "", labels["system_id"])
			assert.Equal(t, uint64(0), metric.GetHistogram().GetSampleCount())
		}
	}
	assert.True(t, found, "csm_migration_workload_downtime_seconds must appear in /metrics before first observation")
}

func TestMigrationMetrics_DuplicateRegistrationDoesNotPanic(t *testing.T) {
	reg := prometheus.NewRegistry()

	first := NewMigrationMetrics(reg, "worker-01")
	second := NewMigrationMetrics(reg, "worker-01")

	require.NotNil(t, first)
	require.NotNil(t, second)
	assert.NotPanics(t, func() {
		second.ObserveDowntime("worker-01", "sys-duplicate", 1.0)
		_, err := reg.Gather()
		require.NoError(t, err)
	})
}

func TestPreflightCollector_NodeStatusGaugeValues(t *testing.T) {
	// gaugeFromRawAnnotations is now the authoritative mapping — it computes
	// the gauge from AnnotationHostChecksStatus + AnnotationDriverStatus directly,
	// bypassing AnnotationStatus to avoid write-interleave races.
	tests := map[string]struct {
		host   string
		driver string
		want   float64
	}{
		"both pass":        {host: "pass", driver: "pass", want: 1},
		"host pass warn":   {host: "warn", driver: "pass", want: 1},
		"host fail":        {host: "fail", driver: "pass", want: 2},
		"driver fail":      {host: "pass", driver: "fail", want: 2},
		"host pending":     {host: "", driver: "pass", want: 0},
		"driver pending":   {host: "pass", driver: "", want: 0},
		"neither reported": {host: "", driver: "", want: 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			annotations := map[string]string{}
			if tc.host != "" {
				annotations[AnnotationHostChecksStatus] = tc.host
			}
			if tc.driver != "" {
				annotations[AnnotationDriverStatus] = tc.driver
			}
			got := gaugeFromRawAnnotations(annotations)
			assert.Equal(t, tc.want, got, "gaugeFromRawAnnotations mismatch for case %q", name)
		})
	}
}
