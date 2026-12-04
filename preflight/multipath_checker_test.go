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

func setupMultipathFile(t *testing.T, value string) string {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "multipath"), []byte(value), 0o644))
	return base
}

func TestMultipathChecker_Enabled(t *testing.T) {
	sysPath := setupMultipathFile(t, "Y\n")
	c := NewMultipathChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Pass, result.Status)
	assert.Equal(t, "nvme-multipath", result.CheckName)
	assert.Empty(t, result.Remediation)
}

func TestMultipathChecker_Disabled(t *testing.T) {
	sysPath := setupMultipathFile(t, "N\n")
	c := NewMultipathChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Warn, result.Status, "disabled multipath should produce Warn, not Fail")
	assert.Contains(t, result.Remediation, "nvme_core.multipath=Y")
}

func TestMultipathChecker_Missing(t *testing.T) {
	sysPath := t.TempDir() // no nvme_core dir
	c := NewMultipathChecker(sysPath)
	result := c.Run(context.Background())

	assert.Equal(t, Warn, result.Status, "missing file should produce Warn, not Fail")
	assert.Contains(t, result.Remediation, "nvme_core.multipath=Y")
}

func TestMultipathChecker_ReadsFromHostMount(t *testing.T) {
	hostSys := setupMultipathFile(t, "Y\n")
	c := NewMultipathChecker(hostSys)

	assert.Equal(t, hostSys, c.sysModulePath)
	result := c.Run(context.Background())
	assert.Equal(t, Pass, result.Status)
}

func TestMultipathChecker_NameAndPriority(t *testing.T) {
	c := NewMultipathChecker("/sys/module")
	assert.Equal(t, "nvme-multipath", c.Name())
	assert.Equal(t, 30, c.Priority())
}
