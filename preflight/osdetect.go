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
	"bufio"
	"fmt"
	"os"
	"strings"
)

// Distro represents a Linux distribution family.
type Distro string

const (
	DistroRHEL    Distro = "rhel"
	DistroSLES    Distro = "sles"
	DistroUbuntu  Distro = "ubuntu"
	DistroCoreOS  Distro = "coreos"
	DistroUnknown Distro = "unknown"
)

// PackageManager represents the OS package management system.
type PackageManager string

const (
	PkgMgrYum           PackageManager = "yum"
	PkgMgrDnf           PackageManager = "dnf"
	PkgMgrApt           PackageManager = "apt"
	PkgMgrZypper        PackageManager = "zypper"
	PkgMgrMachineConfig PackageManager = "machineconfig"
	PkgMgrUnknown       PackageManager = "unknown"
)

// OSInfo holds the detected operating system information.
type OSInfo struct {
	Distro         Distro         `json:"distro"`
	Version        string         `json:"version"`
	IsCoreOS       bool           `json:"isCoreOS"`
	PackageManager PackageManager `json:"packageManager"`
	PrettyName     string         `json:"prettyName"`
}

// readFileFunc is a package-level variable to allow test injection.
var readFileFunc = os.ReadFile

// DetectOS parses /etc/os-release (or a host-mounted variant) and returns OSInfo.
func DetectOS(osReleasePath string) (OSInfo, error) {
	data, err := readFileFunc(osReleasePath)
	if err != nil {
		return OSInfo{Distro: DistroUnknown, PackageManager: PkgMgrUnknown},
			fmt.Errorf("failed to read os-release at %s: %w", osReleasePath, err)
	}
	return ParseOSRelease(string(data)), nil
}

// ParseOSRelease parses the content of an os-release file and returns OSInfo.
func ParseOSRelease(content string) OSInfo {
	fields := parseOSReleaseFields(content)

	id := strings.ToLower(fields["ID"])
	idLike := strings.ToLower(fields["ID_LIKE"])
	version := fields["VERSION_ID"]
	prettyName := fields["PRETTY_NAME"]
	variant := strings.ToLower(fields["VARIANT_ID"])

	info := OSInfo{Version: version, PrettyName: prettyName}

	switch {
	case id == "coreos" || id == "fedora-coreos" || id == "rhcos" ||
		variant == "coreos" || strings.Contains(idLike, "coreos"):
		info.Distro = DistroCoreOS
		info.IsCoreOS = true
		info.PackageManager = PkgMgrMachineConfig
	case id == "rhel" || id == "centos" || id == "rocky" || id == "almalinux" ||
		id == "fedora" || strings.Contains(idLike, "rhel") || strings.Contains(idLike, "fedora"):
		info.Distro = DistroRHEL
		info.PackageManager = resolveRHELPackageManager(version)
	case id == "sles" || id == "sled" || id == "opensuse-leap" || id == "opensuse-tumbleweed" ||
		strings.Contains(idLike, "suse"):
		info.Distro = DistroSLES
		info.PackageManager = PkgMgrZypper
	case id == "ubuntu" || id == "debian" || strings.Contains(idLike, "ubuntu") ||
		strings.Contains(idLike, "debian"):
		info.Distro = DistroUbuntu
		info.PackageManager = PkgMgrApt
	default:
		info.Distro = DistroUnknown
		info.PackageManager = PkgMgrUnknown
	}

	return info
}

func resolveRHELPackageManager(version string) PackageManager {
	if version == "" {
		return PkgMgrDnf
	}
	major := strings.SplitN(version, ".", 2)[0]
	if major >= "8" {
		return PkgMgrDnf
	}
	return PkgMgrYum
}

func parseOSReleaseFields(content string) map[string]string {
	fields := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		fields[parts[0]] = strings.Trim(parts[1], `"'`)
	}
	return fields
}

// InstallCommand returns the OS-specific command to install a package.
func (o OSInfo) InstallCommand(pkg string) string {
	switch o.PackageManager {
	case PkgMgrDnf:
		return fmt.Sprintf("sudo dnf install -y %s", pkg)
	case PkgMgrYum:
		return fmt.Sprintf("sudo yum install -y %s", pkg)
	case PkgMgrApt:
		return fmt.Sprintf("sudo apt-get install -y %s", pkg)
	case PkgMgrZypper:
		return fmt.Sprintf("sudo zypper install -y %s", pkg)
	case PkgMgrMachineConfig:
		return fmt.Sprintf("Apply a MachineConfig to install %s on CoreOS nodes", pkg)
	default:
		return fmt.Sprintf("Install %s using your distribution's package manager", pkg)
	}
}
