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
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// fakeFileInfo is a minimal fs.FileInfo that reports a regular executable file.
type fakeFileInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 1234 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

// executableFile returns a fakeFileInfo that looks like a regular executable (-rwxr-xr-x).
func executableFile(name string) fs.FileInfo {
	return fakeFileInfo{name: name, mode: 0o755}
}

// withStatFound overrides statFile to report that /noderoot/sbin/nvme exists and is executable,
// runs the given test body, and restores the original statFile.
func withStatFound(t *testing.T, fn func()) {
	t.Helper()
	orig := statFile
	statFile = func(path string) (os.FileInfo, error) {
		// Only the first candidate (/sbin/nvme) needs to match; return not-found for others.
		if path == nodeRootPath+"/sbin/nvme" {
			return executableFile("nvme"), nil
		}
		return nil, os.ErrNotExist
	}
	defer func() { statFile = orig }()
	fn()
}

// withStatNotFound overrides statFile so no path is found.
func withStatNotFound(t *testing.T, fn func()) {
	t.Helper()
	orig := statFile
	statFile = func(_ string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	defer func() { statFile = orig }()
	fn()
}

func TestPackageChecker_NvmeCliPresent(t *testing.T) {
	withStatFound(t, func() {
		c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6 (git-478)"), nil
		}
		result := c.Run(context.Background())
		assert.Equal(t, Pass, result.Status)
		assert.Contains(t, result.Message, "2.6")
		assert.Contains(t, result.Message, "/sbin/nvme")
	})
}

func TestPackageChecker_NvmeCliTooOld(t *testing.T) {
	withStatFound(t, func() {
		c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 1.8.1"), nil
		}
		result := c.Run(context.Background())
		assert.Equal(t, Fail, result.Status)
		assert.Contains(t, result.Remediation, "dnf")
		assert.Contains(t, result.Message, "1.8")
	})
}

// TestPackageChecker_NvmeCliNotInstalled — no binary found anywhere under nodeRootPath.
func TestPackageChecker_NvmeCliNotInstalled(t *testing.T) {
	withStatNotFound(t, func() {
		c := NewPackageChecker(OSInfo{Distro: DistroUbuntu, PackageManager: PkgMgrApt})
		result := c.Run(context.Background())
		assert.Equal(t, Fail, result.Status)
		assert.Contains(t, result.Remediation, "apt-get install")
		assert.Contains(t, result.Message, "/sbin/nvme")
	})
}

// TestPackageChecker_NvmeCliExecFails_BothPathsFail — binary found but exec fails
// and binary-read also fails (e.g. unreadable file).
func TestPackageChecker_NvmeCliExecFails_BothPathsFail(t *testing.T) {
	withStatFound(t, func() {
		origRead := readFile
		readFile = func(_ string) ([]byte, error) {
			return nil, fmt.Errorf("read error")
		}
		defer func() { readFile = origRead }()

		c := NewPackageChecker(OSInfo{Distro: DistroUbuntu, PackageManager: PkgMgrApt})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return nil, fmt.Errorf("exec: permission denied")
		}
		result := c.Run(context.Background())
		assert.Equal(t, Fail, result.Status)
		assert.Contains(t, result.Message, "failed to execute")
		assert.Contains(t, result.Remediation, "nvme-cli")
	})
}

// TestPackageChecker_SELinuxFallback — exec fails (SELinux), falls back to
// reading the binary and extracting the embedded version string.
func TestPackageChecker_SELinuxFallback(t *testing.T) {
	withStatFound(t, func() {
		// Simulate a binary that contains "nvme" and a null-delimited "2.16"
		fakeBinary := []byte("ELF\x00nvme version %s\x00\x002.16\x00other data")
		origRead := readFile
		readFile = func(_ string) ([]byte, error) {
			return fakeBinary, nil
		}
		defer func() { readFile = origRead }()

		c := NewPackageChecker(OSInfo{Distro: DistroCoreOS, PackageManager: PkgMgrMachineConfig})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return nil, fmt.Errorf("fork/exec /noderoot/lib64/ld-linux-x86-64.so.2: permission denied")
		}
		result := c.Run(context.Background())
		assert.Equal(t, Pass, result.Status)
		assert.Contains(t, result.Message, "2.16")
		assert.Contains(t, result.Message, "/sbin/nvme")
	})
}

// TestPackageChecker_SELinuxFallback_OldVersion — exec fails, binary contains
// an old version that does not meet the minimum.
func TestPackageChecker_SELinuxFallback_OldVersion(t *testing.T) {
	withStatFound(t, func() {
		fakeBinary := []byte("\x00nvme\x00\x001.8\x00")
		origRead := readFile
		readFile = func(_ string) ([]byte, error) {
			return fakeBinary, nil
		}
		defer func() { readFile = origRead }()

		c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return nil, fmt.Errorf("permission denied")
		}
		result := c.Run(context.Background())
		assert.Equal(t, Fail, result.Status)
		assert.Contains(t, result.Message, "1.8")
		assert.Contains(t, result.Message, "below minimum")
	})
}

// TestPackageChecker_SELinuxFallback_PreformattedString — binary contains
// "nvme version 2.10" as a contiguous text string (Phase 1 match).
func TestPackageChecker_SELinuxFallback_PreformattedString(t *testing.T) {
	withStatFound(t, func() {
		fakeBinary := []byte("some header\x00nvme version 2.10 (git 2.10)\x00")
		origRead := readFile
		readFile = func(_ string) ([]byte, error) {
			return fakeBinary, nil
		}
		defer func() { readFile = origRead }()

		c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
		c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return nil, fmt.Errorf("permission denied")
		}
		result := c.Run(context.Background())
		assert.Equal(t, Pass, result.Status)
		assert.Contains(t, result.Message, "2.10")
	})
}

// TestPackageChecker_FallbackToUsrSbin — /sbin/nvme absent, /usr/sbin/nvme present.
func TestPackageChecker_FallbackToUsrSbin(t *testing.T) {
	orig := statFile
	statFile = func(path string) (os.FileInfo, error) {
		if path == nodeRootPath+"/usr/sbin/nvme" {
			return executableFile("nvme"), nil
		}
		return nil, os.ErrNotExist
	}
	defer func() { statFile = orig }()

	c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
	c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
		return []byte("nvme version 2.16"), nil
	}
	result := c.Run(context.Background())
	assert.Equal(t, Pass, result.Status)
	assert.Contains(t, result.Message, "/usr/sbin/nvme")
}

func TestPackageChecker_OSSpecificRemediation(t *testing.T) {
	tests := map[string]struct {
		os      OSInfo
		wantCmd string
	}{
		"RHEL": {
			os:      OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf},
			wantCmd: "sudo dnf install -y nvme-cli",
		},
		"Ubuntu": {
			os:      OSInfo{Distro: DistroUbuntu, PackageManager: PkgMgrApt},
			wantCmd: "sudo apt-get install -y nvme-cli",
		},
		"SLES": {
			os:      OSInfo{Distro: DistroSLES, PackageManager: PkgMgrZypper},
			wantCmd: "sudo zypper install -y nvme-cli",
		},
		"CoreOS": {
			os:      OSInfo{Distro: DistroCoreOS, PackageManager: PkgMgrMachineConfig},
			wantCmd: "MachineConfig",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			withStatNotFound(t, func() {
				c := NewPackageChecker(tc.os)
				result := c.Run(context.Background())
				assert.Equal(t, Fail, result.Status)
				assert.Contains(t, result.Remediation, tc.wantCmd)
			})
		})
	}
}

func TestPackageChecker_VersionParsing(t *testing.T) {
	tests := map[string]struct {
		output  string
		wantVer string
	}{
		"standard":     {output: "nvme version 2.6 (git-478)", wantVer: "2.6"},
		"simple":       {output: "nvme version 2.0", wantVer: "2.0"},
		"three-part":   {output: "nvme version 2.1.1", wantVer: "2.1"},
		"prefix-v":     {output: "nvme version v2.4", wantVer: "2.4"},
		"colon-format": {output: "nvme-cli version: 2.9", wantVer: "2.9"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			withStatFound(t, func() {
				c := NewPackageChecker(OSInfo{Distro: DistroRHEL, PackageManager: PkgMgrDnf})
				c.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
					return []byte(tc.output), nil
				}
				result := c.Run(context.Background())
				assert.Equal(t, Pass, result.Status)
			})
		})
	}
}

func TestPackageChecker_NameAndPriority(t *testing.T) {
	c := NewPackageChecker(OSInfo{})
	assert.Equal(t, "nvme-cli-version", c.Name())
	assert.Equal(t, 20, c.Priority())
}

// TestPackageChecker_CmdRunnerReceivesResolvedPath verifies that cmdRunner is called
// with the resolved path (e.g. /sbin/nvme), not a bare "nvme" — matching gonvme behavior
// where the full candidate path is passed to buildNVMeCommand.
func TestPackageChecker_CmdRunnerReceivesResolvedPath(t *testing.T) {
	withStatFound(t, func() {
		c := NewPackageChecker(OSInfo{})
		var calledWith string
		c.cmdRunner = func(name string, _ ...string) ([]byte, error) {
			calledWith = name
			return []byte("nvme version 2.6"), nil
		}
		c.Run(context.Background())
		assert.Equal(t, "/sbin/nvme", calledWith, "cmdRunner should receive the resolved absolute path")
	})
}

func TestReadVersionFromBinary_NullDelimited(t *testing.T) {
	origRead := readFile
	defer func() { readFile = origRead }()

	tests := map[string]struct {
		data      []byte
		wantMajor int
		wantMinor int
		wantErr   bool
	}{
		"standard 2.16": {
			data:      []byte("\x00nvme version %s\x00\x002.16\x00rest"),
			wantMajor: 2, wantMinor: 16,
		},
		"preformatted line": {
			data:      []byte("header\x00nvme version 2.10 (git 2.10)\x00"),
			wantMajor: 2, wantMinor: 10,
		},
		"skips 3-component libnvme": {
			// "1.16.2" should NOT match the two-component regex; "2.6" should.
			data:      []byte("\x00nvme version\x00\x001.16.2\x00\x002.6\x00"),
			wantMajor: 2, wantMinor: 6,
		},
		"old version 1.8": {
			data:      []byte("\x00nvme\x00\x001.8\x00"),
			wantMajor: 1, wantMinor: 8,
		},
		"not nvme binary": {
			data:    []byte("\x00some other tool\x00\x002.0\x00"),
			wantErr: true,
		},
		"no version found": {
			data:    []byte("\x00nvme\x00no version here"),
			wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			readFile = func(_ string) ([]byte, error) { return tc.data, nil }
			maj, minor, _, err := readVersionFromBinary("/fake/path")
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.wantMajor, maj)
				assert.Equal(t, tc.wantMinor, minor)
			}
		})
	}
}

func TestReadVersionFromBinary_RejectsUnrelatedHighVersion(t *testing.T) {
	origRead := readFile
	defer func() { readFile = origRead }()

	data := append([]byte("\x00nvme\x00"), make([]byte, nvmeVersionContextWindow+1)...)
	data = append(data, []byte("\x002.7\x00")...)
	readFile = func(_ string) ([]byte, error) { return data, nil }

	_, _, _, err := readVersionFromBinary("/fake/path")

	assert.Error(t, err, "an unrelated high version must not be accepted without nvme-cli context")
}

func TestDefaultDirectCmdRunner_RequiresHostLoader(t *testing.T) {
	orig := statFile
	statFile = func(_ string) (os.FileInfo, error) {
		return nil, os.ErrNotExist
	}
	defer func() { statFile = orig }()

	_, err := defaultDirectCmdRunner("/sbin/nvme", "version")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "host dynamic loader not found")
}
