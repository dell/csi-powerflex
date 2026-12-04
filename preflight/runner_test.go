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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockChecker is a configurable test double for the Checker interface.
type mockChecker struct {
	name     string
	priority int
	result   CheckResult
}

func (m *mockChecker) Name() string                      { return m.name }
func (m *mockChecker) Priority() int                     { return m.priority }
func (m *mockChecker) Run(_ context.Context) CheckResult { return m.result }

// panicChecker always panics.
type panicChecker struct {
	name     string
	priority int
}

func (p *panicChecker) Name() string                      { return p.name }
func (p *panicChecker) Priority() int                     { return p.priority }
func (p *panicChecker) Run(_ context.Context) CheckResult { panic("test panic in checker") }

func TestPreflightRunner_AllPass(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	runner.Register(&mockChecker{
		name: "check-a", priority: 1,
		result: CheckResult{Status: Pass, CheckName: "check-a", Message: "OK", Priority: 1},
	})
	runner.Register(&mockChecker{
		name: "check-b", priority: 2,
		result: CheckResult{Status: Pass, CheckName: "check-b", Message: "OK", Priority: 2},
	})

	report := runner.Run(context.Background())

	assert.Equal(t, "test-node", report.NodeName)
	assert.Equal(t, Pass, report.OverallStatus)
	assert.Len(t, report.CheckResults, 2)
	assert.False(t, report.Timestamp.IsZero())
}

func TestPreflightRunner_FailIfAnyCheckerFails(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	runner.Register(&mockChecker{
		name: "pass-check", priority: 1,
		result: CheckResult{Status: Pass, CheckName: "pass-check", Priority: 1},
	})
	runner.Register(&mockChecker{
		name: "fail-check", priority: 2,
		result: CheckResult{Status: Fail, CheckName: "fail-check", Message: "missing module", Remediation: "modprobe nvme_tcp", Priority: 2},
	})

	report := runner.Run(context.Background())
	assert.Equal(t, Fail, report.OverallStatus)
	assert.Len(t, report.CheckResults, 2)
}

func TestPreflightRunner_WarnIfNoFailButWarnings(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	runner.Register(&mockChecker{
		name: "pass-check", priority: 1,
		result: CheckResult{Status: Pass, CheckName: "pass-check", Priority: 1},
	})
	runner.Register(&mockChecker{
		name: "warn-check", priority: 2,
		result: CheckResult{Status: Warn, CheckName: "warn-check", Message: "multipath not enabled", Priority: 2},
	})

	report := runner.Run(context.Background())
	assert.Equal(t, Warn, report.OverallStatus)
}

func TestPreflightRunner_ResultsOrderedByPriority(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	runner.Register(&mockChecker{name: "low", priority: 30, result: CheckResult{Status: Pass, CheckName: "low", Priority: 30}})
	runner.Register(&mockChecker{name: "high", priority: 10, result: CheckResult{Status: Pass, CheckName: "high", Priority: 10}})
	runner.Register(&mockChecker{name: "mid", priority: 20, result: CheckResult{Status: Pass, CheckName: "mid", Priority: 20}})

	report := runner.Run(context.Background())

	require.Len(t, report.CheckResults, 3)
	assert.Equal(t, "high", report.CheckResults[0].CheckName)
	assert.Equal(t, "mid", report.CheckResults[1].CheckName)
	assert.Equal(t, "low", report.CheckResults[2].CheckName)
}

func TestPreflightRunner_HandlesPanic(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	runner.Register(&panicChecker{name: "panic-check", priority: 1})
	runner.Register(&mockChecker{name: "normal", priority: 2, result: CheckResult{Status: Pass, CheckName: "normal", Priority: 2}})

	report := runner.Run(context.Background())

	assert.Equal(t, Fail, report.OverallStatus)
	require.Len(t, report.CheckResults, 2)
	assert.Equal(t, Fail, report.CheckResults[0].Status)
	assert.Contains(t, report.CheckResults[0].Message, "panicked")
	assert.Equal(t, Pass, report.CheckResults[1].Status)
}

func TestPreflightRunner_HandlesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	runner := NewPreflightRunner("test-node")
	runner.Register(&mockChecker{name: "check-a", priority: 1, result: CheckResult{Status: Pass, CheckName: "check-a", Priority: 1}})

	report := runner.Run(ctx)

	assert.Equal(t, Fail, report.OverallStatus)
	assert.Contains(t, report.CheckResults[0].Message, "skipped")
}

func TestPreflightRunner_EmptyCheckers(t *testing.T) {
	runner := NewPreflightRunner("test-node")
	report := runner.Run(context.Background())

	assert.Equal(t, Pass, report.OverallStatus)
	assert.Empty(t, report.CheckResults)
}

func TestOverallStatusFromResults(t *testing.T) {
	tests := map[string]struct {
		results []CheckResult
		want    CheckStatus
	}{
		"empty":                  {results: nil, want: Pass},
		"all pass":               {results: []CheckResult{{Status: Pass}, {Status: Pass}}, want: Pass},
		"fail overrides warn":    {results: []CheckResult{{Status: Warn}, {Status: Fail}}, want: Fail},
		"warn without fail":      {results: []CheckResult{{Status: Pass}, {Status: Warn}}, want: Warn},
		"pending without fail":   {results: []CheckResult{{Status: Pass}, {Status: Pending}}, want: Pending},
		"fail overrides pending": {results: []CheckResult{{Status: Pending}, {Status: Fail}}, want: Fail},
		"pending overrides warn": {results: []CheckResult{{Status: Warn}, {Status: Pending}}, want: Pending},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, OverallStatusFromResults(tc.results))
		})
	}
}

func TestNodeReport_JSONSerialization(t *testing.T) {
	report := NodeReport{
		NodeName: "worker-01", OverallStatus: Pass,
		CheckResults: []CheckResult{{Status: Pass, CheckName: "kernel-modules", Message: "OK", Priority: 10, Duration: 150 * time.Millisecond}},
		Timestamp:    time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC),
	}

	data, err := json.Marshal(report)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, "worker-01", parsed["nodeName"])
	assert.Equal(t, "pass", parsed["overallStatus"])

	results := parsed["checkResults"].([]interface{})
	first := results[0].(map[string]interface{})
	assert.Equal(t, "150ms", first["duration"])
}

func TestCheckResult_JSONOmitsEmptyRemediation(t *testing.T) {
	result := CheckResult{Status: Pass, CheckName: "test", Message: "OK", Priority: 1, Duration: 10 * time.Millisecond}
	data, err := json.Marshal(result)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &parsed))
	_, hasRemediation := parsed["remediation"]
	assert.False(t, hasRemediation)
}
