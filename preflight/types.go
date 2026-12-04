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
	"time"
)

// CheckStatus represents the outcome of a preflight check.
type CheckStatus string

const (
	// Pass indicates the check passed successfully.
	Pass CheckStatus = "pass"
	// Fail indicates the check failed — migration readiness is blocked.
	Fail CheckStatus = "fail"
	// Warn indicates a non-blocking warning — migration can proceed but with advisory.
	Warn CheckStatus = "warn"
	// Pending indicates the check could not be executed (e.g., driver not yet running).
	// The check should be retried when conditions change. The driver's PreflightCollector
	// resolves pending checks by combining Job annotations with its own array-level status.
	Pending CheckStatus = "pending"
)

// CheckResult holds the structured outcome of a single preflight check.
type CheckResult struct {
	// Status is the outcome of the check (pass, fail, warn).
	Status CheckStatus `json:"status"`
	// CheckName identifies the check that produced this result.
	CheckName string `json:"checkName"`
	// Message is a human-readable description of the outcome.
	Message string `json:"message"`
	// Remediation provides actionable steps when the check does not pass.
	Remediation string `json:"remediation,omitempty"`
	// Priority controls the ordering of results (lower = higher priority).
	Priority int `json:"priority"`
	// Duration records how long the check took to execute.
	Duration time.Duration `json:"duration"`
}

// MarshalJSON provides custom JSON serialization for CheckResult,
// rendering Duration as a human-readable string.
func (cr CheckResult) MarshalJSON() ([]byte, error) {
	type Alias CheckResult
	return json.Marshal(&struct {
		Alias
		Duration string `json:"duration"`
	}{
		Alias:    Alias(cr),
		Duration: cr.Duration.String(),
	})
}

// Checker is the interface that all preflight checks must implement.
type Checker interface {
	// Name returns a unique identifier for this checker.
	Name() string
	// Run executes the check and returns a CheckResult.
	Run(ctx context.Context) CheckResult
	// Priority returns the ordering priority (lower = higher priority).
	Priority() int
}

// NodeReport aggregates the results of all preflight checks for a single node.
type NodeReport struct {
	// NodeName identifies the Kubernetes node that was validated.
	NodeName string `json:"nodeName"`
	// OverallStatus is the aggregate status across all checks.
	OverallStatus CheckStatus `json:"overallStatus"`
	// CheckResults contains the individual results, ordered by priority.
	CheckResults []CheckResult `json:"checkResults"`
	// Timestamp records when the validation was performed.
	Timestamp time.Time `json:"timestamp"`
	// DetectedOS captures the host OS info detected during the preflight run.
	// It is used by AnnotationWriter to generate OS-specific remediation guidance
	// in the preflight-remediation Node annotation (FR-3.1). Not serialised to
	// JSON (json:"-") because OSInfo is an internal implementation detail;
	// the structured remediation output is written to the annotation separately.
	DetectedOS OSInfo `json:"-"`
}

// CheckerNameArrayConnectivity is the canonical Name() value for the array-level
// connectivity/version check. It is owned by the CSI driver startup path (not the
// preflight Job), so AnnotationWriter skips results with this name when computing
// the host-checks annotation to avoid attributing driver-owned results to the Job.
const CheckerNameArrayConnectivity = "array-connectivity"

// OverallStatusFromResults computes the aggregate status from a slice of CheckResults.
// If any result is Fail, overall is Fail. If any is Pending (and none Fail), overall is Pending.
// If any is Warn (and none Fail/Pending), overall is Warn. Otherwise, overall is Pass.
func OverallStatusFromResults(results []CheckResult) CheckStatus {
	overall := Pass
	for _, r := range results {
		switch r.Status {
		case Fail:
			return Fail
		case Pending:
			if overall != Fail {
				overall = Pending
			}
		case Warn:
			if overall == Pass {
				overall = Warn
			}
		}
	}
	return overall
}
