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
	"sort"
	"time"
)

// Runner registers and executes preflight checkers, producing a NodeReport.
type Runner struct {
	checkers []Checker
	nodeName string
}

// NewPreflightRunner creates a new runner for the given node.
func NewPreflightRunner(nodeName string) *Runner {
	return &Runner{
		nodeName: nodeName,
	}
}

// Register adds a checker to the runner.
func (r *Runner) Register(c Checker) {
	r.checkers = append(r.checkers, c)
}

// Run executes all registered checkers and produces a NodeReport.
// Checkers are sorted by priority (ascending). Each checker runs with
// panic recovery. If a checker panics, its result is recorded as Fail.
func (r *Runner) Run(ctx context.Context) NodeReport {
	sorted := make([]Checker, len(r.checkers))
	copy(sorted, r.checkers)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Priority() < sorted[j].Priority()
	})

	results := make([]CheckResult, 0, len(sorted))
	for _, c := range sorted {
		result := r.runSingle(ctx, c)
		results = append(results, result)
	}

	return NodeReport{
		NodeName:      r.nodeName,
		OverallStatus: OverallStatusFromResults(results),
		CheckResults:  results,
		Timestamp:     time.Now().UTC(),
	}
}

// runSingle executes a single checker with panic recovery.
func (r *Runner) runSingle(ctx context.Context, c Checker) (result CheckResult) {
	start := time.Now()

	defer func() {
		if rec := recover(); rec != nil {
			result = CheckResult{
				Status:      Fail,
				CheckName:   c.Name(),
				Message:     fmt.Sprintf("checker panicked: %v", rec),
				Remediation: "Internal error — review checker implementation.",
				Priority:    c.Priority(),
				Duration:    time.Since(start),
			}
		}
	}()

	select {
	case <-ctx.Done():
		return CheckResult{
			Status:      Fail,
			CheckName:   c.Name(),
			Message:     fmt.Sprintf("checker skipped: %v", ctx.Err()),
			Remediation: "Increase timeout or reduce number of checks.",
			Priority:    c.Priority(),
			Duration:    time.Since(start),
		}
	default:
	}

	result = c.Run(ctx)
	result.Duration = time.Since(start)
	return result
}
