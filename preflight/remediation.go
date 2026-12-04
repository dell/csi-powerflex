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
	"sort"
	"strings"
)

// RemediationItem describes a single actionable fix for a failed check.
type RemediationItem struct {
	// FailedCheck is the name of the check that failed or warned.
	FailedCheck string `json:"failedCheck"`
	// Impact explains why this failure matters for migration readiness.
	Impact string `json:"impact"`
	// Steps are the ordered remediation actions to resolve the issue.
	Steps []string `json:"steps"`
	// Priority controls the ordering (lower = resolve first).
	Priority int `json:"priority"`
}

// RemediationReport aggregates all remediation items for a node, ordered by priority.
type RemediationReport struct {
	Items []RemediationItem `json:"items"`
}

// checkImpact maps check names to their migration-readiness impact descriptions.
var checkImpact = map[string]string{
	"kernel-modules":             "NVMe kernel modules are required for NVMe/TCP transport. Without them, the node cannot communicate with PowerFlex storage over NVMe/TCP.",
	"nvme-cli-version":           "nvme-cli is the user-space tool for NVMe device management. Version >= 2.0 is required for NVMe/TCP target discovery and connection management.",
	"nvme-multipath":             "NVMe native multipath provides high-availability path failover. While not required, it is strongly recommended for production deployments.",
	CheckerNameArrayConnectivity: "Array version >= 4.0 and NVMe/TCP target discovery are required. The CSI driver verifies these during startup and sets the NVMe/TCP topology key only when both pass.",
}

// BuildRemediationReport creates a prioritized remediation report from check results.
// Only non-Pass results are included. Results are ordered by priority (lower = first).
func BuildRemediationReport(results []CheckResult, _ OSInfo) RemediationReport {
	var items []RemediationItem

	for _, r := range results {
		if r.Status == Pass {
			continue
		}
		impact := checkImpact[r.CheckName]
		if impact == "" {
			impact = "This check affects migration readiness."
		}

		steps := parseRemediationSteps(r.Remediation)
		items = append(items, RemediationItem{
			FailedCheck: r.CheckName,
			Impact:      impact,
			Steps:       steps,
			Priority:    r.Priority,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Priority < items[j].Priority
	})

	return RemediationReport{Items: items}
}

// parseRemediationSteps splits remediation text into individual step strings.
func parseRemediationSteps(remediation string) []string {
	if remediation == "" {
		return nil
	}
	var steps []string
	for _, line := range strings.Split(remediation, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			steps = append(steps, line)
		}
	}
	return steps
}
