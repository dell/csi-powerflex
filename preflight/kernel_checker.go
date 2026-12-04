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
	"os"
	"path/filepath"
	"strings"
	"time"
)

// requiredKernelModules lists the NVMe kernel modules required for NVMe/TCP transport.
var requiredKernelModules = []string{"nvme_core", "nvme_fabrics", "nvme_tcp"}

// KernelModuleChecker verifies that required NVMe kernel modules are loaded.
type KernelModuleChecker struct {
	sysModulePath string
}

// NewKernelModuleChecker creates a checker that inspects the given sysfs module path
// (e.g., "/sys/module" or a host-mounted "/host/sys/module").
func NewKernelModuleChecker(sysModulePath string) *KernelModuleChecker {
	return &KernelModuleChecker{sysModulePath: sysModulePath}
}

// Name returns the checker identifier.
func (k *KernelModuleChecker) Name() string { return "kernel-modules" }

// Priority returns the execution priority (lower = earlier).
func (k *KernelModuleChecker) Priority() int { return 10 }

// Run checks for the presence of each required kernel module directory under sysfs.
func (k *KernelModuleChecker) Run(_ context.Context) CheckResult {
	start := time.Now()
	var missing []string

	for _, mod := range requiredKernelModules {
		modPath := filepath.Join(k.sysModulePath, mod)
		if _, err := os.Stat(modPath); err != nil {
			// Treat any stat error (NotExist, permission denied, I/O error) as the
			// module being unavailable. A non-NotExist error yields a false Pass
			// for a module that may not be loaded (L1 fix).
			missing = append(missing, mod)
		}
	}

	if len(missing) == 0 {
		return CheckResult{
			Status:    Pass,
			CheckName: k.Name(),
			Message:   fmt.Sprintf("All required kernel modules loaded: %s", strings.Join(requiredKernelModules, ", ")),
			Priority:  k.Priority(),
			Duration:  time.Since(start),
		}
	}

	return CheckResult{
		Status:      Fail,
		CheckName:   k.Name(),
		Message:     fmt.Sprintf("Missing kernel modules: %s", strings.Join(missing, ", ")),
		Remediation: buildKernelRemediation(missing),
		Priority:    k.Priority(),
		Duration:    time.Since(start),
	}
}

// buildKernelRemediation produces actionable remediation text for missing kernel modules.
func buildKernelRemediation(missing []string) string {
	var b strings.Builder
	b.WriteString("Load the missing kernel modules and configure persistence:\n")
	for _, m := range missing {
		fmt.Fprintf(&b, "  modprobe %s\n", m)
	}
	b.WriteString("To persist across reboots, add the modules to /etc/modules-load.d/nvme-tcp.conf:\n")
	for _, m := range missing {
		fmt.Fprintf(&b, "  echo '%s' >> /etc/modules-load.d/nvme-tcp.conf\n", m)
	}
	return b.String()
}
