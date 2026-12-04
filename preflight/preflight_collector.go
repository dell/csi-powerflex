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
	"fmt"
	"os"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// gaugeFromRawAnnotations computes the Prometheus gauge value directly from the
// two authoritative raw annotation values, bypassing AnnotationStatus entirely.
//
// This eliminates the write-interleave race identified in review: both the
// preflight Job (AnnotationWriter) and the driver (DriverStartupAnnotator) do a
// Get → compute combined FinalStatus → Patch(AnnotationStatus). If they
// interleave (Job reads driver=∅, driver writes pass, Job writes
// status=driver-pending), AnnotationStatus stays at driver-pending even though
// both sides have passed. Because AnnotationStatus is never rewritten after
// that, the gauge stays at 0 indefinitely.
//
// By computing the gauge from AnnotationHostChecksStatus and AnnotationDriverStatus
// on every Collect tick the collector always reflects the latest state of both
// annotations, regardless of which write arrived last.
//
// Gauge values: 1 = ready, 2 = not-ready/fail, 0 = pending/unknown.
func gaugeFromRawAnnotations(annotations map[string]string) float64 {
	hostStatus := annotations[AnnotationHostChecksStatus]
	driverStatus := annotations[AnnotationDriverStatus]
	finalStatus := ComputeFinalStatus(hostStatus, driverStatus)
	switch finalStatus {
	case FinalStatusReady:
		return 1
	case FinalStatusNotReady:
		return 2
	default:
		return 0
	}
}

// PreflightCollector reads Node annotations and exposes the combined migration
// readiness status as a Prometheus gauge. It is a pure reader — it never writes
// annotations. The two annotation owners are:
//
//   - preflight Job (AnnotationHostChecksStatus) — one-shot, operator-triggered
//   - DriverStartupAnnotator (AnnotationDriverStatus + AnnotationStatus) — one-shot at driver startup
//
// The gauge value reflects AnnotationStatus (a FinalStatus string):
//
//	1 = "ready"                (both host checks and driver startup passed)
//	2 = "not-ready"            (at least one check failed)
//	0 = "host-checks-pending"  (driver pass, Job not yet run)
//	0 = "driver-pending"       (Job passed, driver not yet written)
//	0 = absent                 (neither source has reported yet)
type Collector struct {
	clientset         kubernetes.Interface
	nodeName          string
	nodeStatusGauge   prometheus.Gauge
	durationHistogram prometheus.Histogram
	// lastObservedJobTime tracks the preflight-timestamp annotation value from
	// the last Collect tick. The duration histogram is only observed when the
	// Job timestamp changes — preventing double-counting across periodic ticks.
	lastObservedJobTime string
}

// NewPreflightCollector creates a collector that reads annotations for the given node.
func NewPreflightCollector(cs kubernetes.Interface, nodeName string, reg prometheus.Registerer) *Collector {
	nodeStatus := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "csm_migration_node_status",
		Help:        "Migration readiness status (0=pending/unknown, 1=ready, 2=not-ready)",
		ConstLabels: prometheus.Labels{"node_name": nodeName},
	})

	durationHist := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:        "csm_migration_preflight_duration_seconds",
		Help:        "Duration of preflight Job host-level checks per node in seconds",
		Buckets:     []float64{1, 5, 10, 15, 30, 60},
		ConstLabels: prometheus.Labels{"node_name": nodeName},
	})

	// Use Register instead of MustRegister to avoid panicking on duplicate
	// registration (e.g. a second startCollectors pass or collector re-init).
	// On AlreadyRegisteredError, extract the existing collector from the error
	// and reassign the local variable so the returned Collector points at the
	// instance that the registry already holds — not an unregistered copy.
	// Without this, Collect() would update metrics that Prometheus never scrapes.
	if err := reg.Register(nodeStatus); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok := are.ExistingCollector.(prometheus.Gauge); ok {
				nodeStatus = existing
			}
		} else {
			fmt.Fprintf(os.Stderr, "WARNING: failed to register csm_migration_node_status: %v\n", err)
		}
	}
	if err := reg.Register(durationHist); err != nil {
		if are, ok := err.(prometheus.AlreadyRegisteredError); ok {
			if existing, ok := are.ExistingCollector.(prometheus.Histogram); ok {
				durationHist = existing
			}
		} else {
			fmt.Fprintf(os.Stderr, "WARNING: failed to register csm_migration_preflight_duration_seconds: %v\n", err)
		}
	}

	return &Collector{
		clientset:         cs,
		nodeName:          nodeName,
		nodeStatusGauge:   nodeStatus,
		durationHistogram: durationHist,
	}
}

// Name returns the collector identifier.
func (pc *Collector) Name() string { return "preflight-collector" }

// Collect reads Node annotations and updates Prometheus metrics.
//
// The gauge is computed from AnnotationHostChecksStatus and AnnotationDriverStatus
// directly (via gaugeFromRawAnnotations / ComputeFinalStatus) rather than from
// the pre-computed AnnotationStatus string. This eliminates the write-interleave
// race where a Job write and a driver write can leave AnnotationStatus stuck at
// "driver-pending" even though both sides have passed — because AnnotationStatus
// is never rewritten by either side after their one-shot write, but the two raw
// annotations are always current.
//
//	1 = ready (both host checks and driver startup passed)
//	2 = not-ready / fail (at least one check failed)
//	0 = pending (one or both halves not yet reported)
//
// The duration histogram is observed at most once per distinct Job run: it records
// when AnnotationTimestamp changes from the previously-seen value, preventing
// double-counting across periodic Collect ticks.
func (pc *Collector) Collect(ctx context.Context) error {
	node, err := pc.clientset.CoreV1().Nodes().Get(ctx, pc.nodeName, metav1.GetOptions{})
	if err != nil {
		pc.nodeStatusGauge.Set(0)
		return err
	}

	annotations := node.Annotations
	if annotations == nil {
		pc.nodeStatusGauge.Set(0)
		return nil
	}

	pc.nodeStatusGauge.Set(gaugeFromRawAnnotations(annotations))

	// Only record the duration when the Job timestamp is new — prevents the same
	// observation from being added to the histogram on every 30 s Collect tick.
	jobTimestamp := annotations[AnnotationTimestamp]
	if jobTimestamp != "" && jobTimestamp != pc.lastObservedJobTime {
		durationStr := annotations[AnnotationDuration]
		if durationStr != "" {
			if dur, parseErr := strconv.ParseFloat(durationStr, 64); parseErr == nil {
				pc.durationHistogram.Observe(dur)
			}
		}
		pc.lastObservedJobTime = jobTimestamp
	}

	return nil
}
