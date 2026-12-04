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
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// annotationUpdateMaxRetries is the maximum number of retry attempts for
// full-object Update calls (used by DriverStartupAnnotator). AnnotationWriter
// uses a merge Patch, which does not conflict-retry.
const annotationUpdateMaxRetries = 3

const (
	// AnnotationPrefix is the prefix for all preflight Node annotations.
	AnnotationPrefix = "csi-vxflexos.dellemc.com/"

	// AnnotationStatus is the FINAL computed status combining host checks and NVMe driver.
	// Values: "ready" | "not-ready" | "host-checks-pending" | "driver-pending" | "fail"
	// Written by AnnotationWriter (Job) and DriverStartupAnnotator (driver); read by PreflightCollector for the gauge.
	AnnotationStatus = AnnotationPrefix + "preflight-status"

	// AnnotationHostChecksStatus records the result of the one-shot preflight Job host checks.
	// Values: "pass" | "fail" | "warn"
	// Written exclusively by the preflight Job; never overwritten by the driver.
	AnnotationHostChecksStatus = AnnotationPrefix + "preflight-host-checks-status"

	// AnnotationDriverStatus records the one-shot driver startup readiness result.
	// Values: "pass" | "fail"
	// Written once by DriverStartupAnnotator at driver startup and on NodeGetInfo calls.
	// If the driver is not running in NVMe mode this annotation is absent.
	AnnotationDriverStatus = AnnotationPrefix + "preflight-driver-status"

	// AnnotationDriverTimestamp records when NVMe driver was last checked (RFC3339).
	AnnotationDriverTimestamp = AnnotationPrefix + "preflight-driver-timestamp"

	// AnnotationDuration records total preflight Job duration in seconds.
	AnnotationDuration = AnnotationPrefix + "preflight-duration"
	// AnnotationChecks records the number of checks executed by the Job.
	AnnotationChecks = AnnotationPrefix + "preflight-checks"
	// AnnotationFailed records comma-separated names of failed/warned checks from the Job.
	AnnotationFailed = AnnotationPrefix + "preflight-failed"
	// AnnotationTimestamp records when the preflight Job executed (RFC3339).
	AnnotationTimestamp = AnnotationPrefix + "preflight-timestamp"
	// AnnotationRemediation stores structured JSON remediation guidance for failed checks.
	// This provides the operator with fix steps directly via kubectl without needing Job logs.
	AnnotationRemediation = AnnotationPrefix + "preflight-remediation"

	// AnnotationDriverReason stores the human-readable failure reason when NVMe driver fails.
	// Written by DriverStartupAnnotator on failure; deleted on recovery.
	AnnotationDriverReason = AnnotationPrefix + "preflight-driver-reason"
)

// FinalStatus represents the computed end-to-end migration readiness of a node,
// combining the one-shot host-level preflight Job result with ongoing NVMe driver.
type FinalStatus string

const (
	// FinalStatusReady — both host checks (Job) and NVMe driver (driver) passed.
	// Node is ready for SDC-to-NVMe/TCP migration.
	FinalStatusReady FinalStatus = "ready"

	// FinalStatusNotReady — one or more checks failed. See AnnotationFailed for details.
	FinalStatusNotReady FinalStatus = "not-ready"

	// FinalStatusHostChecksPending — driver is running in NVMe mode and driver is good,
	// but the preflight Job has not run yet. Host-level checks (kernel modules, nvme-cli,
	// multipath) are unverified. Run the preflight Job to complete validation.
	FinalStatusHostChecksPending FinalStatus = "host-checks-pending"

	// FinalStatusDriverPending — preflight Job host checks passed, but the driver has not
	// yet reported NVMe driver. This can happen when the Job ran before the driver started.
	// The driver will update this status on its next collector tick (within 30s of startup).
	FinalStatusDriverPending FinalStatus = "driver-pending"
)

// ComputeFinalStatus derives the FinalStatus from the two independent check results.
// hostStatus is from AnnotationHostChecksStatus (written by the Job, empty if Job never ran).
// driverStatus is from AnnotationDriverStatus (written by the driver, empty if not running).
//
// A driverStatus of "pending" is treated as not-yet-determined (same as ""):
// the driver may write "pending" as an intermediate state between startup and
// the first successful probe completion (up to 30 s) so observers never see a
// stale or missing annotation.
// Once the probe completes, the value is replaced by "pass" or "fail".
func ComputeFinalStatus(hostStatus, driverStatus string) FinalStatus {
	hostRan := hostStatus != ""
	driverRan := driverStatus != "" && driverStatus != "pending"

	switch {
	// Both sources have reported — compute combined verdict
	case hostRan && driverRan:
		hostOK := hostStatus == string(Pass) || hostStatus == string(Warn)
		driverOK := driverStatus == string(Pass)
		if hostOK && driverOK {
			return FinalStatusReady
		}
		return FinalStatusNotReady

	// Only driver driver has reported — host checks not yet run
	case !hostRan && driverRan:
		if driverStatus == string(Pass) {
			return FinalStatusHostChecksPending
		}
		return FinalStatusNotReady

	// Only Job has reported — driver not yet running / not in NVMe mode
	case hostRan && !driverRan:
		hostOK := hostStatus == string(Pass) || hostStatus == string(Warn)
		if hostOK {
			return FinalStatusDriverPending
		}
		return FinalStatusNotReady

	// Neither has reported — both Job and driver are outstanding.
	// FinalStatusDriverPending is returned here because from the operator's
	// perspective the first actionable step is "wait for the driver to start
	// and write its half". The name is slightly misleading when the Job also
	// has not run yet, but changing the value would be a breaking annotation
	// contract change for existing consumers. The gauge maps both pending
	// states to 0 (not-validated), so dashboards are unaffected.
	default:
		return FinalStatusDriverPending
	}
}

// AnnotationWriter writes preflight results as annotations on Kubernetes Node objects.
type AnnotationWriter struct {
	clientset kubernetes.Interface
}

// NewAnnotationWriter creates a writer using the given Kubernetes clientset.
func NewAnnotationWriter(cs kubernetes.Interface) *AnnotationWriter {
	return &AnnotationWriter{clientset: cs}
}

// Write updates the Node's annotations with preflight Job results (host-level checks only).
// It writes AnnotationHostChecksStatus with the Job's overall host result, then recomputes
// the combined AnnotationStatus (FinalStatus) by reading the current driver annotation.
// The driver's DriverStartupAnnotator writes AnnotationDriverStatus independently.
//
// Uses a JSON merge patch so only the job-owned annotation keys are modified;
// all other node fields are left untouched. No conflict-retry loop is needed
// since merge patches on individual annotation keys are conflict-safe.
func (w *AnnotationWriter) Write(ctx context.Context, report NodeReport) error {
	// Pre-compute host-level results.
	var hostResults []CheckResult
	var failedChecks []string
	for _, r := range report.CheckResults {
		if r.CheckName == CheckerNameArrayConnectivity {
			// Skip — owned by DriverStartupAnnotator, not the Job.
			continue
		}
		hostResults = append(hostResults, r)
		if r.Status == Fail || r.Status == Warn {
			failedChecks = append(failedChecks, r.CheckName)
		}
	}

	// Sum durations of host-only checks (excludes CheckerNameArrayConnectivity).
	var totalDuration time.Duration
	for _, r := range hostResults {
		totalDuration += r.Duration
	}

	hostOverall := OverallStatusFromResults(hostResults)

	// Read current node state to obtain the driver status so we can compute
	// the combined FinalStatus annotation. A single Get is sufficient here —
	// the merge-patch write below is conflict-safe for annotation updates.
	node, err := w.clientset.CoreV1().Nodes().Get(ctx, report.NodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get node %s: %w", report.NodeName, err)
	}
	driverStatus := ""
	if node.Annotations != nil {
		driverStatus = node.Annotations[AnnotationDriverStatus]
	}

	// Build the annotation map for the merge patch.
	finalStatus := ComputeFinalStatus(string(hostOverall), driverStatus)
	newAnnotations := map[string]interface{}{
		AnnotationHostChecksStatus: string(hostOverall),
		AnnotationDuration:         fmt.Sprintf("%.3f", totalDuration.Seconds()),
		AnnotationChecks:           fmt.Sprintf("%d", len(hostResults)),
		AnnotationFailed:           strings.Join(failedChecks, ","),
		AnnotationTimestamp:        report.Timestamp.Format(time.RFC3339),
		AnnotationStatus:           string(finalStatus),
	}

	// Write structured remediation JSON so operators can read it via kubectl
	// without needing to access Job logs. Per ER FR-3.1, every failure must
	// include: what failed, why it matters, and exact resolution steps.
	remReport := BuildRemediationReport(hostResults, report.DetectedOS)
	if len(remReport.Items) > 0 {
		remJSON, marshalErr := json.Marshal(remReport)
		if marshalErr == nil {
			newAnnotations[AnnotationRemediation] = string(remJSON)
		}
	} else {
		// Set to null in the merge patch to delete the annotation on a re-run
		// where all checks now pass.
		newAnnotations[AnnotationRemediation] = nil
	}

	// Apply as a JSON merge patch — only the keys in this patch are modified;
	// all other node fields (including other annotations) are untouched.
	// Unlike a full Update, a merge patch does not conflict with concurrent
	// writes by DriverStartupAnnotator, eliminating the conflict-retry loop
	// and removing the need for the nodes/update RBAC verb on the preflight SA.
	patchPayload := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": newAnnotations,
		},
	}
	patchBytes, marshalErr := json.Marshal(patchPayload)
	if marshalErr != nil {
		return fmt.Errorf("failed to marshal annotation patch for node %s: %w", report.NodeName, marshalErr)
	}
	_, err = w.clientset.CoreV1().Nodes().Patch(ctx, report.NodeName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("failed to patch node %s annotations: %w", report.NodeName, err)
	}
	return nil
}
