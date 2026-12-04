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

	"github.com/stretchr/testify/assert"
)

func TestBatchOrchestrator_RespectsBatchSize(t *testing.T) {
	nodes := []string{"node-1", "node-2", "node-3", "node-4", "node-5"}
	bo := NewBatchOrchestrator(2)
	batches := bo.CreateBatches(nodes)

	assert.Len(t, batches, 3, "5 nodes with batch size 2 should produce 3 batches")
	assert.Len(t, batches[0], 2)
	assert.Len(t, batches[1], 2)
	assert.Len(t, batches[2], 1)
}

func TestBatchOrchestrator_MixedResults(t *testing.T) {
	reports := []NodeReport{
		{NodeName: "node-1", OverallStatus: Pass},
		{NodeName: "node-2", OverallStatus: Fail},
		{NodeName: "node-3", OverallStatus: Warn},
	}

	summary := AggregateSummary(reports)
	assert.Equal(t, 3, summary.TotalNodes)
	assert.Equal(t, 1, summary.PassCount)
	assert.Equal(t, 1, summary.FailCount)
	assert.Equal(t, 1, summary.WarnCount)
	assert.Equal(t, Fail, summary.OverallStatus)
}

func TestBatchOrchestrator_AllPassSummary(t *testing.T) {
	reports := []NodeReport{
		{NodeName: "node-1", OverallStatus: Pass},
		{NodeName: "node-2", OverallStatus: Pass},
	}

	summary := AggregateSummary(reports)
	assert.Equal(t, Pass, summary.OverallStatus)
	assert.Equal(t, 2, summary.PassCount)
}

func TestBatchOrchestrator_SingleNodeBatch(t *testing.T) {
	bo := NewBatchOrchestrator(10)
	batches := bo.CreateBatches([]string{"only-node"})

	assert.Len(t, batches, 1)
	assert.Equal(t, []string{"only-node"}, batches[0])
}

func TestBatchOrchestrator_EmptyNodes(t *testing.T) {
	bo := NewBatchOrchestrator(5)
	batches := bo.CreateBatches(nil)

	assert.Empty(t, batches)
}

// TestAggregateSummary_PendingCountedAsFail verifies that Pending reports are
// tracked in PendingCount and cause the overall status to be Fail (not Pass).
func TestAggregateSummary_PendingCountedAsFail(t *testing.T) {
	reports := []NodeReport{
		{NodeName: "node-1", OverallStatus: Pass},
		{NodeName: "node-2", OverallStatus: Pending},
	}

	summary := AggregateSummary(reports)
	assert.Equal(t, 2, summary.TotalNodes)
	assert.Equal(t, 1, summary.PassCount)
	assert.Equal(t, 0, summary.FailCount)
	assert.Equal(t, 1, summary.PendingCount, "pending count must be tracked")
	assert.Equal(t, Fail, summary.OverallStatus, "pending nodes must surface as overall Fail")
}

// TestAggregateSummary_AllPendingIsFail ensures a fully-pending set is not silently OK.
func TestAggregateSummary_AllPendingIsFail(t *testing.T) {
	reports := []NodeReport{
		{NodeName: "node-1", OverallStatus: Pending},
	}

	summary := AggregateSummary(reports)
	assert.Equal(t, Fail, summary.OverallStatus)
	assert.Equal(t, 1, summary.PendingCount)
}

// TestNewBatchOrchestrator_ZeroOrNegativeSizeDefaultsToOne verifies that
// NewBatchOrchestrator clamps non-positive batch sizes to 1.
func TestNewBatchOrchestrator_ZeroOrNegativeSizeDefaultsToOne(t *testing.T) {
	for _, size := range []int{0, -1, -100} {
		bo := NewBatchOrchestrator(size)
		batches := bo.CreateBatches([]string{"n1", "n2", "n3"})
		assert.Len(t, batches, 3, "batch size %d should default to 1 — one node per batch", size)
		for _, b := range batches {
			assert.Len(t, b, 1, "each batch must contain exactly 1 node when size was clamped")
		}
	}
}

// TestAggregateSummary_WarnOnlyGivesWarnStatus verifies the warn-only path.
func TestAggregateSummary_WarnOnlyGivesWarnStatus(t *testing.T) {
	reports := []NodeReport{
		{NodeName: "node-1", OverallStatus: Warn},
		{NodeName: "node-2", OverallStatus: Warn},
	}
	summary := AggregateSummary(reports)
	assert.Equal(t, Warn, summary.OverallStatus)
	assert.Equal(t, 2, summary.WarnCount)
	assert.Equal(t, 0, summary.FailCount)
}
