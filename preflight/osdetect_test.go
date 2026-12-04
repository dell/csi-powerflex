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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOSRelease_RHEL9(t *testing.T) {
	info := ParseOSRelease(`NAME="Red Hat Enterprise Linux"
ID="rhel"
ID_LIKE="fedora"
VERSION_ID="9.2"
PRETTY_NAME="Red Hat Enterprise Linux 9.2 (Plow)"`)
	assert.Equal(t, DistroRHEL, info.Distro)
	assert.Equal(t, "9.2", info.Version)
	assert.Equal(t, PkgMgrDnf, info.PackageManager)
	assert.False(t, info.IsCoreOS)
}

func TestParseOSRelease_RHEL7_UsesYum(t *testing.T) {
	info := ParseOSRelease(`ID="rhel"
VERSION_ID="7.9"`)
	assert.Equal(t, DistroRHEL, info.Distro)
	assert.Equal(t, PkgMgrYum, info.PackageManager)
}

func TestParseOSRelease_SLES(t *testing.T) {
	info := ParseOSRelease(`ID="sles"
ID_LIKE="suse"
VERSION_ID="15.4"`)
	assert.Equal(t, DistroSLES, info.Distro)
	assert.Equal(t, PkgMgrZypper, info.PackageManager)
}

func TestParseOSRelease_Ubuntu(t *testing.T) {
	info := ParseOSRelease(`ID=ubuntu
ID_LIKE=debian
VERSION_ID="22.04"`)
	assert.Equal(t, DistroUbuntu, info.Distro)
	assert.Equal(t, PkgMgrApt, info.PackageManager)
}

func TestParseOSRelease_CoreOS(t *testing.T) {
	info := ParseOSRelease(`ID=fedora
VARIANT_ID=coreos
VERSION_ID="38"`)
	assert.Equal(t, DistroCoreOS, info.Distro)
	assert.True(t, info.IsCoreOS)
	assert.Equal(t, PkgMgrMachineConfig, info.PackageManager)
}

func TestParseOSRelease_RHCOS(t *testing.T) {
	info := ParseOSRelease(`ID="rhcos"
ID_LIKE="rhel fedora"
VERSION_ID="4.18"`)
	assert.Equal(t, DistroCoreOS, info.Distro)
	assert.True(t, info.IsCoreOS)
	assert.Equal(t, PkgMgrMachineConfig, info.PackageManager)
}

func TestParseOSRelease_Unknown(t *testing.T) {
	info := ParseOSRelease(`ID="customos"
VERSION_ID="1.0"`)
	assert.Equal(t, DistroUnknown, info.Distro)
	assert.Equal(t, PkgMgrUnknown, info.PackageManager)
}

func TestParseOSRelease_Empty(t *testing.T) {
	info := ParseOSRelease("")
	assert.Equal(t, DistroUnknown, info.Distro)
}

func TestDetectOS_Success(t *testing.T) {
	orig := readFileFunc
	defer func() { readFileFunc = orig }()
	readFileFunc = func(_ string) ([]byte, error) {
		return []byte(`ID="rhel"` + "\n" + `VERSION_ID="9.2"`), nil
	}
	info, err := DetectOS("/host/etc/os-release")
	require.NoError(t, err)
	assert.Equal(t, DistroRHEL, info.Distro)
}

func TestDetectOS_FileNotFound(t *testing.T) {
	orig := readFileFunc
	defer func() { readFileFunc = orig }()
	readFileFunc = func(_ string) ([]byte, error) { return nil, fmt.Errorf("no such file") }
	info, err := DetectOS("/nonexistent")
	require.Error(t, err)
	assert.Equal(t, DistroUnknown, info.Distro)
}

func TestOSInfo_InstallCommand(t *testing.T) {
	tests := map[string]struct {
		pm   PackageManager
		want string
	}{
		"dnf":           {PkgMgrDnf, "sudo dnf install -y nvme-cli"},
		"yum":           {PkgMgrYum, "sudo yum install -y nvme-cli"},
		"apt":           {PkgMgrApt, "sudo apt-get install -y nvme-cli"},
		"zypper":        {PkgMgrZypper, "sudo zypper install -y nvme-cli"},
		"machineconfig": {PkgMgrMachineConfig, "Apply a MachineConfig to install nvme-cli on CoreOS nodes"},
		"unknown":       {PkgMgrUnknown, "Install nvme-cli using your distribution's package manager"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, OSInfo{PackageManager: tc.pm}.InstallCommand("nvme-cli"))
		})
	}
}
