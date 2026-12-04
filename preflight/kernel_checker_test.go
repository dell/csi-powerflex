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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupModuleDir(t *testing.T, modules ...string) string {
	t.Helper()
	base := t.TempDir()
	for _, m := range modules {
		require.NoError(t, os.MkdirAll(filepath.Join(base, m), 0o755))
	}
	return base
}

func TestKernelModuleChecker_AllPresent(t *testing.T) {
	sysPath := setupModuleDir(t, "nvme_core", "nvme_fabrics", "nvme_tcp")
	c := NewKernelModuleChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Pass, result.Status)
	assert.Equal(t, "kernel-modules", result.CheckName)
	assert.Empty(t, result.Remediation)
}

func TestKernelModuleChecker_MissingSingle(t *testing.T) {
	sysPath := setupModuleDir(t, "nvme_core", "nvme_fabrics")
	c := NewKernelModuleChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Fail, result.Status)
	assert.Contains(t, result.Message, "nvme_tcp")
	assert.Contains(t, result.Remediation, "modprobe nvme_tcp")
	assert.Contains(t, result.Remediation, "/etc/modules-load.d/nvme-tcp.conf")
}

func TestKernelModuleChecker_MissingMultiple(t *testing.T) {
	sysPath := setupModuleDir(t) // no modules
	c := NewKernelModuleChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Fail, result.Status)
	assert.Contains(t, result.Message, "nvme_core")
	assert.Contains(t, result.Message, "nvme_fabrics")
	assert.Contains(t, result.Message, "nvme_tcp")
	assert.Contains(t, result.Remediation, "modprobe")
}

func TestKernelModuleChecker_ReadsFromHostSysPath(t *testing.T) {
	hostSys := setupModuleDir(t, "nvme_core", "nvme_fabrics", "nvme_tcp")
	c := NewKernelModuleChecker(hostSys)

	assert.Equal(t, hostSys, c.sysModulePath)
	result := c.Run(context.Background())
	assert.Equal(t, Pass, result.Status)
}

func TestKernelModuleChecker_NameAndPriority(t *testing.T) {
	c := NewKernelModuleChecker("/sys/module")
	assert.Equal(t, "kernel-modules", c.Name())
	assert.Equal(t, 10, c.Priority())
}

func TestKernelModuleChecker_RemediationIncludesPersistence(t *testing.T) {
	sysPath := setupModuleDir(t, "nvme_core") // missing nvme_fabrics, nvme_tcp
	c := NewKernelModuleChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Fail, result.Status)
	assert.Contains(t, result.Remediation, "/etc/modules-load.d/nvme-tcp.conf")
	assert.Contains(t, result.Remediation, "modprobe nvme_fabrics")
	assert.Contains(t, result.Remediation, "modprobe nvme_tcp")
}
