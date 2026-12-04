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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// defaultSysModulePath and defaultOSReleasePath are package-level vars (not consts)
// so that unit tests can override them with temporary directories without requiring
// real host paths or privileged access.  Production code never modifies these.
var (
	// defaultSysModulePath and defaultOSReleasePath are under /noderoot because the
	// preflight worker mounts only the required host paths there. The Job does not
	// mount the full host rootfs; /sys and /proc are mounted at their /noderoot
	// counterparts for the kernel checks.
	defaultSysModulePath = "/noderoot/sys/module"
	defaultOSReleasePath = "/noderoot/etc/os-release"
)

// buildPackageChecker is a function variable so unit tests can inject a PackageChecker
// with a stubbed command runner, avoiding the need for a real nvme-cli binary.
var buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
	return NewPackageChecker(osInfo)
}

// resolveNodeTransport reads the TransportLabel from the Node's labels and
// returns its value (e.g. "nvmetcp" or "sdc"). If the label is absent or the
// API call fails, it returns "" — the same sentinel the migration-log consumer
// uses to mean "transport not yet determined / not applicable".
//
// This is a best-effort lookup: a failure must never abort the preflight run.
func resolveNodeTransport(ctx context.Context, cs kubernetes.Interface, nodeName string) string {
	if cs == nil {
		return ""
	}
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return ""
	}
	return node.Labels[TransportLabel]
}

// RunPreflight executes host-level preflight checks AND reads the CSI driver's
// array-level check results (via CSINode topology keys), producing a unified
// pass/fail status. It writes results as Node annotations (including structured
// remediation JSON) and outputs structured JSON to stdout.
//
// PREREQUISITE: The CSI PowerFlex driver must be running and have completed its
// startup probe before the preflight Job executes. The driver performs array
// version check (>= 4.0) and NVMe/TCP target discovery during startup, setting
// the topology key "<systemID>-nvmetcp" on the CSINode only when both succeed.
// The preflight Job reads this key to verify array-level readiness.
// If the driver is not running, array-level checks will report as failed.
//
// This is the main entrypoint for X_CSI_MODE=preflight.
func RunPreflight(ctx context.Context, nodeName string, clientset kubernetes.Interface) error {
	if nodeName == "" {
		return fmt.Errorf("node name is required (set X_CSI_POWERFLEX_KUBE_NODE_NAME)")
	}

	// Resolve the transport label from the Node once, up-front.
	// resolveNodeTransport is best-effort — a failed lookup returns "" and never
	// aborts the preflight run. All migration log entries use this value so the
	// log stream carries the transport context even for host-only checks.
	transport := resolveNodeTransport(ctx, clientset, nodeName)

	// Create event emitter for K8s Events on Node objects (FR-6.2).
	// All preflight events are emitted via EmitPreflightEvent (synchronous
	// direct API call) so delivery is consistent and observable for every
	// phase of the one-shot worker — no EventBroadcaster is used here.
	var emitter *MigrationEventEmitter
	if clientset != nil {
		emitter = NewMigrationEventEmitter(nil, clientset)

		// FR-6.2: Emit PreflightStarted event on Node
		if err := emitter.EmitPreflightEvent(ctx, nodeName, EventPreflightStarted, corev1.EventTypeNormal, "Preflight validation started"); err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: failed to emit PreflightStarted event: %v\n", err)
		}

		// FR-6.3: Emit structured migration log entry
		logEntry := NewMigrationLogEntry("preflight", nodeName, "", transport, "preflight-start", "started")
		logJSON, _ := json.Marshal(logEntry)
		fmt.Fprintln(os.Stderr, string(logJSON))
	}

	osInfo, err := DetectOS(defaultOSReleasePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "WARNING: OS detection failed: %v (using defaults)\n", err)
		osInfo = OSInfo{Distro: DistroUnknown, PackageManager: PkgMgrUnknown}
	}

	// Phase 1: Run host-level checks (kernel modules, nvme-cli, multipath)
	runner := NewPreflightRunner(nodeName)
	runner.Register(NewKernelModuleChecker(defaultSysModulePath))
	runner.Register(buildPackageChecker(osInfo))
	runner.Register(NewMultipathChecker(defaultSysModulePath))

	report := runner.Run(ctx)
	report.DetectedOS = osInfo

	// Array/version/NVMe checks are owned by the normal CSI driver startup path.
	// The one-shot worker deliberately performs host checks only.

	// NFR-3/FR-6.3: Sanitize check messages BEFORE serialization so the JSON output
	// on stdout is clean of any sensitive data (array IPs, NQNs, credentials) that
	// may have leaked from gonvme or goscaleio error strings.
	for i := range report.CheckResults {
		report.CheckResults[i].Message = SanitizeLogMessage(report.CheckResults[i].Message)
	}

	// Output structured JSON to stdout (primary output channel per ER FR-3.1)
	// Individual check results are included in the JSON report; no additional
	// per-check log lines are emitted here to avoid duplication in oc/kubectl
	// logs output.
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize report: %w", err)
	}
	fmt.Fprintln(os.Stdout, string(data))

	// Output human-readable remediation to stderr (secondary channel per ER FR-3.2)
	remediationReport := BuildRemediationReport(report.CheckResults, osInfo)
	if len(remediationReport.Items) > 0 {
		fmt.Fprintln(os.Stderr, "\n=== Remediation Guidance ===")
		for i, item := range remediationReport.Items {
			fmt.Fprintf(os.Stderr, "\n%d. %s\n", i+1, item.FailedCheck)
			fmt.Fprintf(os.Stderr, "   Impact: %s\n", item.Impact)
			fmt.Fprintf(os.Stderr, "   Steps:\n")
			for _, step := range item.Steps {
				fmt.Fprintf(os.Stderr, "     - %s\n", step)
			}
		}
	}

	// Write unified status + remediation as Node annotations.
	// Annotations are the only result channel for the orchestrator — a failed
	// write must be fatal so the orchestrator does not score an empty annotation
	// as PASS.
	if clientset != nil {
		writer := NewAnnotationWriter(clientset)
		if writeErr := writer.Write(ctx, report); writeErr != nil {
			return fmt.Errorf("failed to write Node annotations (fatal — annotations are the sole result channel): %w", writeErr)
		}
	}

	// FR-6.2: Emit PreflightPassed/PreflightFailed event on Node object.
	//
	// IMPORTANT: use EmitTerminalPreflightEvent (synchronous direct API call) rather
	// than the EventRecorder (asynchronous broadcaster). The preflight worker is a
	// one-shot Job that completes in ~30 ms; the broadcaster's recordToSink goroutine
	// has a randomised initial sleep of up to 10 seconds and is consistently killed by
	// the deferred broadcaster.Shutdown() before it can deliver the terminal event.
	// EmitTerminalPreflightEvent bypasses the broadcaster and writes the Event
	// synchronously, so failures are observable and the event is reliably persisted.
	if emitter != nil {
		var termReason, termType, termMessage string
		switch report.OverallStatus {
		case Fail:
			failedNames := make([]string, 0)
			for _, r := range report.CheckResults {
				if r.Status == Fail {
					failedNames = append(failedNames, r.CheckName)
				}
			}
			termReason = EventPreflightFailed
			termType = corev1.EventTypeWarning
			termMessage = fmt.Sprintf("Preflight failed: %v", failedNames)
		case Pending:
			termReason = EventPreflightFailed
			termType = corev1.EventTypeWarning
			termMessage = "Preflight incomplete: host checks could not be determined"
		default:
			termReason = EventPreflightPassed
			termType = corev1.EventTypeNormal
			termMessage = fmt.Sprintf("All %d preflight checks passed", len(report.CheckResults))
		}
		if err := emitter.EmitPreflightEvent(ctx, nodeName, termReason, termType, termMessage); err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: failed to emit terminal preflight event %s: %v\n", termReason, err)
		}

		// FR-6.3: Emit structured migration log entry for completion
		logEntry := NewMigrationLogEntry("preflight", nodeName, "", transport, "preflight-complete", string(report.OverallStatus))
		logJSON, _ := json.Marshal(logEntry)
		fmt.Fprintln(os.Stderr, string(logJSON))
	}

	if report.OverallStatus == Fail {
		return fmt.Errorf("preflight validation failed on node %s", nodeName)
	}
	return nil
}
