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
	"github.com/prometheus/client_golang/prometheus"
)

// MigrationMetrics holds Prometheus metrics for migration-phase telemetry.
type MigrationMetrics struct {
	// WorkloadDowntime records the real end-to-end workload downtime during
	// SDC-to-NVMe/TCP migration: from NodeUnpublish on the SDC node (IO stops)
	// to NodePublish completion on the NVMe node (IO resumes). This matches the
	// BR NFR-1 / Q13 definition: "from pod eviction to Pod Ready on target node".
	// Buckets cover the expected range: seconds to minutes.
	WorkloadDowntime *prometheus.HistogramVec
}

// NewMigrationMetrics creates and registers migration metrics with the given registerer.
// nodeName is used to pre-initialize the histogram so it appears in /metrics output
// immediately at driver startup (before any migration completes), making it visible
// in dashboards and alerts even with zero observations.
// systemID is not known at startup so only node_name is pre-initialized; the
// system_id dimension is populated lazily on the first real observation.
//
// If the metric is already registered (e.g. duplicate MigrationHook init), the
// existing registration is reused — the driver does not panic on re-init.
func NewMigrationMetrics(reg prometheus.Registerer, nodeName string) *MigrationMetrics {
	hist := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "csm_migration_workload_downtime_seconds",
		Help: "End-to-end workload downtime during SDC-to-NVMe/TCP migration: " +
			"from NodeUnpublish on the SDC node (IO stops) to NodePublish " +
			"completion on the NVMe node (IO resumes). Matches BR NFR-1 Q13 definition.",
		Buckets: []float64{5, 10, 30, 60, 120, 300, 600},
	}, []string{"node_name", "system_id"})

	if err := reg.Register(hist); err != nil {
		// Already registered — retrieve the existing collector so we share it.
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok2 := are.ExistingCollector.(*prometheus.HistogramVec); ok2 {
				hist = existing
			}
		}
		// If the type assertion fails we keep the new histogram unregistered;
		// observations will still be collected locally.
	}

	m := &MigrationMetrics{WorkloadDowntime: hist}
	// Pre-initialize with an empty system_id so the metric appears in /metrics
	// from startup even before the first migration completes.
	if nodeName != "" {
		m.WorkloadDowntime.WithLabelValues(nodeName, "")
	}
	return m
}

// ObserveDowntime records a real workload downtime observation.
func (m *MigrationMetrics) ObserveDowntime(nodeName, systemID string, durationSeconds float64) {
	m.WorkloadDowntime.WithLabelValues(nodeName, systemID).Observe(durationSeconds)
}
