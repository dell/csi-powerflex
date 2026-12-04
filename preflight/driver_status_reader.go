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
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// CSIDriverName is the CSI driver name used in CSINode topology keys.
	CSIDriverName = "csi-vxflexos.dellemc.com"
	// nvmeTCPTopologySuffix is appended to the systemID in the topology key when NVMe/TCP is active.
	nvmeTCPTopologySuffix = "-nvmetcp"
)

// DriverStatusReader reads the CSI driver's array-level check results from
// CSINode topology keys. The CSI driver sets the topology key
// "<driverName>/<systemID>-nvmetcp" only when array version >= 4.0 AND
// NVMe/TCP target discovery succeeds. If the key is absent, array-level
// checks have not passed.
//
// # Design — intentionally NOT called from RunPreflight or RunOrchestrator
//
// The production preflight status path uses Node annotations, not CSINode
// topology keys:
//
//   - AnnotationDriverStatus  — written by DriverStartupAnnotator at driver startup
//   - AnnotationHostChecksStatus — written by the preflight Job
//   - AnnotationStatus         — combined final status read by RunOrchestrator
//     and PreflightCollector
//
// DriverStatusReader is retained as an out-of-band diagnostic utility for:
//   - Runbook tooling that needs to inspect CSI topology directly
//   - Integration tests that verify driver-side readiness independently
//   - Manual cluster diagnostics (e.g. `kubectl get csinode`)
//
// Integrating it into RunOrchestrator would create a second production
// readiness path and duplicate the annotation-based status contract.
// Do NOT add calls from production code paths without replacing the annotation
// contract intentionally.
//
// PREREQUISITE: The CSI driver must be running and have completed its startup
// probe (nodeProbe + populateNodeTopology) before reading topology keys.
// If the driver is not running, all checks will report "not-validated".
type DriverStatusReader struct {
	clientset kubernetes.Interface
}

// ArrayCheckResult holds the result of reading driver-side array-level checks.
type ArrayCheckResult struct {
	// NVMeTCPTopologyFound is true if the CSINode has a -nvmetcp topology key.
	NVMeTCPTopologyFound bool
	// TopologyKeys lists all topology keys found for this driver on the node.
	TopologyKeys []string
	// DriverFound is true if the CSI driver entry exists in the CSINode object.
	DriverFound bool
}

// NewDriverStatusReader creates a reader for the given Kubernetes clientset.
func NewDriverStatusReader(cs kubernetes.Interface) *DriverStatusReader {
	return &DriverStatusReader{clientset: cs}
}

// ReadArrayStatus reads the CSINode object for the given node and checks
// whether the CSI driver has set the NVMe/TCP topology key.
func (r *DriverStatusReader) ReadArrayStatus(ctx context.Context, nodeName string) (ArrayCheckResult, error) {
	result := ArrayCheckResult{}

	csiNode, err := r.clientset.StorageV1().CSINodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return result, fmt.Errorf("failed to read CSINode for %s: %w (is the CSI driver running?)", nodeName, err)
	}

	for _, driver := range csiNode.Spec.Drivers {
		if driver.Name != CSIDriverName {
			continue
		}
		result.DriverFound = true
		if driver.TopologyKeys != nil {
			result.TopologyKeys = driver.TopologyKeys
			for _, key := range driver.TopologyKeys {
				if strings.HasSuffix(key, nvmeTCPTopologySuffix) {
					result.NVMeTCPTopologyFound = true
					break
				}
			}
		}
		break
	}

	return result, nil
}

// ToCheckResult converts the array status reading into a preflight CheckResult
// so it can be included in the unified NodeReport.
func (r *DriverStatusReader) ToCheckResult(arrayStatus ArrayCheckResult) CheckResult {
	if !arrayStatus.DriverFound {
		return CheckResult{
			Status:    Fail,
			CheckName: CheckerNameArrayConnectivity,
			Message:   "CSI driver not found in CSINode — driver may not be running or has not completed startup",
			Remediation: "Ensure the CSI PowerFlex driver is deployed and running on this node before running preflight.\n" +
				"Check: kubectl get pods -n <namespace> -l app=csi-vxflexos-node\n" +
				"The driver must complete its startup probe (array version check + NVMe/TCP target discovery) first.",
			Priority: 5,
		}
	}

	if !arrayStatus.NVMeTCPTopologyFound {
		return CheckResult{
			Status:    Fail,
			CheckName: CheckerNameArrayConnectivity,
			Message:   fmt.Sprintf("NVMe/TCP topology key not found in CSINode (found keys: %v)", arrayStatus.TopologyKeys),
			Remediation: "The CSI driver did not set the NVMe/TCP topology key. This means either:\n" +
				"  1. Array version is below 4.0 (NVMe/TCP requires PowerFlex >= 4.0)\n" +
				"  2. NVMe/TCP target discovery failed (SDT endpoints unreachable on port 4420)\n" +
				"  3. BlockProtocol is not set to 'auto' or 'nvmetcp'\n" +
				"Check driver logs: kubectl logs -n <namespace> -l app=csi-vxflexos-node -c driver\n" +
				"Look for: 'array version', 'NVMe targets', 'configureAutoBlockProtocol'",
			Priority: 5,
		}
	}

	return CheckResult{
		Status:    Pass,
		CheckName: CheckerNameArrayConnectivity,
		Message:   fmt.Sprintf("NVMe/TCP topology key found — array version >= 4.0 and targets discoverable (keys: %v)", arrayStatus.TopologyKeys),
		Priority:  5,
	}
}
