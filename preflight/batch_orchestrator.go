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

// BatchOrchestrator manages parallel preflight validation across multiple nodes.
type BatchOrchestrator struct {
	batchSize int
}

// NewBatchOrchestrator creates an orchestrator with the given batch size.
func NewBatchOrchestrator(batchSize int) *BatchOrchestrator {
	if batchSize <= 0 {
		batchSize = 1
	}
	return &BatchOrchestrator{batchSize: batchSize}
}

// CreateBatches splits nodes into batches of the configured size.
func (bo *BatchOrchestrator) CreateBatches(nodes []string) [][]string {
	if len(nodes) == 0 {
		return nil
	}

	var batches [][]string
	for i := 0; i < len(nodes); i += bo.batchSize {
		end := i + bo.batchSize
		if end > len(nodes) {
			end = len(nodes)
		}
		batches = append(batches, nodes[i:end])
	}
	return batches
}

// BatchSummary holds the aggregate results across all nodes.
type BatchSummary struct {
	TotalNodes    int         `json:"totalNodes"`
	PassCount     int         `json:"passCount"`
	FailCount     int         `json:"failCount"`
	WarnCount     int         `json:"warnCount"`
	PendingCount  int         `json:"pendingCount"`
	OverallStatus CheckStatus `json:"overallStatus"`
}

// AggregateSummary computes overall statistics from a set of node reports.
// Pending reports (checks could not execute) are tracked separately and
// treated as non-passing for the overall status.
//
// This is a public API intended for use by integration tests and external
// tooling that collects NodeReport objects across a full run. RunOrchestrator
// uses raw counters internally (it reads annotations, not NodeReport structs),
// so AggregateSummary is not called from that path.
func AggregateSummary(reports []NodeReport) BatchSummary {
	s := BatchSummary{TotalNodes: len(reports), OverallStatus: Pass}
	for _, r := range reports {
		switch r.OverallStatus {
		case Pass:
			s.PassCount++
		case Fail:
			s.FailCount++
		case Warn:
			s.WarnCount++
		case Pending:
			s.PendingCount++
		}
	}
	if s.FailCount > 0 || s.PendingCount > 0 {
		s.OverallStatus = Fail
	} else if s.WarnCount > 0 {
		s.OverallStatus = Warn
	}
	return s
}
