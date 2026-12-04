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
	"path/filepath"
	"strings"
	"time"
)

const multipathRemediation = `Enable NVMe native multipath for production HA:
  echo 'options nvme_core multipath=Y' > /etc/modprobe.d/nvme-multipath.conf
  Reboot or reload the module: modprobe -r nvme_core && modprobe nvme_core multipath=Y
  Verify: cat /sys/module/nvme_core/parameters/multipath
  Kernel boot parameter alternative: add nvme_core.multipath=Y to GRUB_CMDLINE_LINUX`

// MultipathChecker verifies that NVMe native multipath is enabled.
type MultipathChecker struct {
	sysModulePath string
}

// NewMultipathChecker creates a checker that reads the multipath parameter
// from the given sysfs module path.
func NewMultipathChecker(sysModulePath string) *MultipathChecker {
	return &MultipathChecker{sysModulePath: sysModulePath}
}

// Name returns the checker identifier.
func (m *MultipathChecker) Name() string { return "nvme-multipath" }

// Priority returns the execution priority.
func (m *MultipathChecker) Priority() int { return 30 }

// Run checks /sys/module/nvme_core/parameters/multipath and returns Warn (not Fail) if not "Y".
func (m *MultipathChecker) Run(_ context.Context) CheckResult {
	start := time.Now()

	mpPath := filepath.Join(m.sysModulePath, "nvme_core", "parameters", "multipath")
	data, err := readFileFunc(mpPath)
	if err != nil {
		return CheckResult{
			Status:      Warn,
			CheckName:   m.Name(),
			Message:     fmt.Sprintf("Could not read NVMe multipath parameter: %v", err),
			Remediation: multipathRemediation,
			Priority:    m.Priority(),
			Duration:    time.Since(start),
		}
	}

	val := strings.TrimSpace(string(data))
	if val == "Y" {
		return CheckResult{
			Status:    Pass,
			CheckName: m.Name(),
			Message:   "NVMe native multipath is enabled",
			Priority:  m.Priority(),
			Duration:  time.Since(start),
		}
	}

	return CheckResult{
		Status:      Warn,
		CheckName:   m.Name(),
		Message:     fmt.Sprintf("NVMe native multipath is not enabled (current value: %q)", val),
		Remediation: multipathRemediation,
		Priority:    m.Priority(),
		Duration:    time.Since(start),
	}
}
