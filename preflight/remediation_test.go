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
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemediation_SingleFailure(t *testing.T) {
	result := CheckResult{
		Status:      Fail,
		CheckName:   "kernel-modules",
		Message:     "Missing kernel modules: nvme_tcp",
		Remediation: "modprobe nvme_tcp",
		Priority:    10,
	}

	report := BuildRemediationReport([]CheckResult{result}, OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
	require.Len(t, report.Items, 1)
	assert.Equal(t, "kernel-modules", report.Items[0].FailedCheck)
	assert.NotEmpty(t, report.Items[0].Impact)
	assert.NotEmpty(t, report.Items[0].Steps)
}

func TestRemediation_MultipleFailuresAllReported(t *testing.T) {
	results := []CheckResult{
		{Status: Fail, CheckName: "kernel-modules", Message: "missing nvme_tcp", Remediation: "modprobe nvme_tcp", Priority: 10},
		{Status: Fail, CheckName: "nvme-cli-version", Message: "not installed", Remediation: "dnf install nvme-cli", Priority: 20},
		{Status: Warn, CheckName: "nvme-multipath", Message: "not enabled", Remediation: "enable multipath", Priority: 30},
	}

	report := BuildRemediationReport(results, OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
	assert.Len(t, report.Items, 3, "all failures and warnings should be reported")
}

func TestRemediation_OrderedByPriority(t *testing.T) {
	results := []CheckResult{
		{Status: Fail, CheckName: "nvme-cli-version", Remediation: "install", Priority: 20},
		{Status: Warn, CheckName: "nvme-multipath", Remediation: "enable", Priority: 30},
		{Status: Fail, CheckName: "kernel-modules", Remediation: "modprobe", Priority: 10},
	}

	report := BuildRemediationReport(results, OSInfo{})
	require.Len(t, report.Items, 3)
	assert.Equal(t, "kernel-modules", report.Items[0].FailedCheck, "kernel should be first (priority 10)")
	assert.Equal(t, "nvme-cli-version", report.Items[1].FailedCheck, "package should be second (priority 20)")
	assert.Equal(t, "nvme-multipath", report.Items[2].FailedCheck, "multipath should be last (priority 30)")
}

func TestRemediation_DistroSpecificCommands(t *testing.T) {
	results := []CheckResult{
		{Status: Fail, CheckName: "nvme-cli-version", Message: "not installed", Remediation: "sudo dnf install -y nvme-cli", Priority: 20},
	}

	report := BuildRemediationReport(results, OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
	require.Len(t, report.Items, 1)
	found := false
	for _, s := range report.Items[0].Steps {
		if s == "sudo dnf install -y nvme-cli" {
			found = true
		}
	}
	assert.True(t, found, "remediation should include OS-specific install command")
}

func TestRemediation_JSONSerialization(t *testing.T) {
	results := []CheckResult{
		{Status: Fail, CheckName: "kernel-modules", Message: "missing nvme_tcp", Remediation: "modprobe nvme_tcp", Priority: 10},
	}

	report := BuildRemediationReport(results, OSInfo{Distro: DistroRHEL})
	data, err := json.Marshal(report)
	require.NoError(t, err)

	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &parsed))
	items, ok := parsed["items"].([]interface{})
	require.True(t, ok)
	assert.Len(t, items, 1)

	item := items[0].(map[string]interface{})
	assert.Equal(t, "kernel-modules", item["failedCheck"])
	assert.NotEmpty(t, item["impact"])
	steps, ok := item["steps"].([]interface{})
	require.True(t, ok)
	assert.NotEmpty(t, steps)
}

func TestRemediation_PassResultsExcluded(t *testing.T) {
	results := []CheckResult{
		{Status: Pass, CheckName: "kernel-modules", Priority: 10},
		{Status: Fail, CheckName: "nvme-cli-version", Remediation: "install", Priority: 20},
	}

	report := BuildRemediationReport(results, OSInfo{})
	assert.Len(t, report.Items, 1, "pass results should not appear in remediation")
	assert.Equal(t, "nvme-cli-version", report.Items[0].FailedCheck)
}

func TestRemediation_NoFailures(t *testing.T) {
	results := []CheckResult{
		{Status: Pass, CheckName: "kernel-modules", Priority: 10},
		{Status: Pass, CheckName: "nvme-cli-version", Priority: 20},
	}

	report := BuildRemediationReport(results, OSInfo{})
	assert.Empty(t, report.Items)
}
