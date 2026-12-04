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
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// cmdTimeout is the maximum duration for executing the nvme-cli binary.
	// If the command hangs (e.g. blocked on a kernel call), the context
	// cancellation terminates it so the preflight Job stays within its
	// NFR-1 30 s target.
	cmdTimeout = 15 * time.Second
)

const (
	minNvmeCliMajor = 2
	minNvmeCliMinor = 0

	// nodeRootPath is the host-path mount point for the specific directories
	// exposed to the preflight container. The preflight Job mounts only the
	// binary, loader, library, and kernel/config paths required by these checks —
	// never the full host rootfs — to satisfy NFR-2.
	nodeRootPath = "/noderoot"
)

// nvmeDefaultPaths is the same search order gonvme uses (getPaths() in gonvme_tcp_fc.go).
var nvmeDefaultPaths = []string{"/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}

// hostLoaderPaths covers the dynamic loader locations used by the supported
// Linux architectures. The loader is invoked from the host-path mount so the
// host nvme-cli binary uses host libraries rather than the container's image.
var hostLoaderPaths = []string{
	"/lib64/ld-linux-x86-64.so.2",
	"/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2",
	"/lib64/ld-linux-aarch64.so.1",
	"/lib/ld-linux-aarch64.so.1",
}

// hostLibraryPaths are passed to the host dynamic loader. They are mounted
// below nodeRootPath and never overlay the container's own library paths.
var hostLibraryPaths = []string{
	"/noderoot/lib64",
	"/noderoot/usr/lib64",
	"/noderoot/lib",
	"/noderoot/usr/lib",
}

// CmdRunner is a function type for executing external commands, enabling test injection.
type CmdRunner func(name string, args ...string) ([]byte, error)

// statFile is a package-level var so tests can override filesystem stat checks.
var statFile = os.Stat

// readFile is a package-level var so tests can inject fake binary content
// for the SELinux fallback path (readVersionFromBinary).
var readFile = os.ReadFile

// nvmeBinaryVersionRe matches null-delimited two-component version strings
// (e.g. \x002.16\x00) in ELF binaries. Three-component versions like
// "1.16.2" are naturally excluded because the character after the second
// component is "." not "\x00".
var nvmeBinaryVersionRe = regexp.MustCompile(`\x00(\d{1,3})\.(\d{1,3})\x00`)

// nvmeVersionContextWindow is the number of bytes to search before and after a
// null-delimited version match to look for nvme-cli identity keywords. A larger
// window makes the context check more permissive; 512 bytes is wide enough to
// cover typical .rodata layout without spanning unrelated sections.
const nvmeVersionContextWindow = 512

// nvmeVersionContextKeywords are byte sequences that must appear near a Phase-2
// null-delimited version match for it to be accepted as the nvme-cli version.
// These phrases appear in nvme-cli's own embedded strings but are absent from
// libnvme, NVMe specification text, or other libraries that might also embed a
// bare "2.x" version string.
var nvmeVersionContextKeywords = [][]byte{
	[]byte("nvme version"),
	[]byte("nvme-cli"),
	[]byte("nvme cli"),
}

// versionNearContext reports whether any nvme-cli context keyword appears
// within nvmeVersionContextWindow bytes of the given position in data.
// This guards Phase-2 against false positives from embedded libnvme or
// NVMe-spec version strings that share the same null-delimited format.
func versionNearContext(data []byte, pos int) bool {
	start := pos - nvmeVersionContextWindow
	if start < 0 {
		start = 0
	}
	end := pos + nvmeVersionContextWindow
	if end > len(data) {
		end = len(data)
	}
	window := data[start:end]
	for _, kw := range nvmeVersionContextKeywords {
		if bytes.Contains(bytes.ToLower(window), kw) {
			return true
		}
	}
	return false
}

// versionRegex captures major.minor from strings like "nvme version 2.6 (git-478)" or "nvme-cli version: 2.9"
var versionRegex = regexp.MustCompile(`(?:version[:\s]*)\s*v?(\d+)\.(\d+)`)

// PackageChecker verifies that nvme-cli >= 2.0 is installed on the host.
//
// Resolution strategy:
//  1. Walk the default paths in order: /sbin/nvme, /usr/sbin/nvme, /usr/local/sbin/nvme
//  2. For each candidate, stat it under nodeRootPath (e.g. /noderoot/sbin/nvme)
//  3. Execute the first found binary through the host dynamic loader, with the
//     mounted host library paths. No chroot, host-root mount, or extra Linux
//     capability is required.
type PackageChecker struct {
	osInfo    OSInfo
	cmdRunner CmdRunner
}

// NewPackageChecker creates a checker with OS-aware remediation.
func NewPackageChecker(osInfo OSInfo) *PackageChecker {
	return &PackageChecker{
		osInfo:    osInfo,
		cmdRunner: defaultDirectCmdRunner,
	}
}

// defaultDirectCmdRunner executes the host binary through the host dynamic
// loader, without chroot. This avoids requiring CAP_SYS_CHROOT / uid 0, making
// the preflight Job compatible with restricted SCCs (e.g. OpenShift
// restricted-v2). The binary and loader are both selected from host-path
// mounts under /noderoot.
//
// Note: the subprocess timeout is bounded by cmdTimeout (15 s) derived from
// context.Background(), not from the ctx passed to PackageChecker.Run. The
// CmdRunner function signature does not accept a context, so outer-context
// cancellation (e.g. JobActiveDeadlineSeconds expiry) is not propagated to
// the subprocess. For the 30 s/node NFR-1 target this is acceptable since
// cmdTimeout provides sufficient per-command protection.
func defaultDirectCmdRunner(name string, args ...string) ([]byte, error) {
	loader := ""
	for _, candidate := range hostLoaderPaths {
		hostPath := filepath.Join(nodeRootPath, candidate)
		info, err := statFile(hostPath)
		if err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			loader = hostPath
			break
		}
	}
	if loader == "" {
		return nil, fmt.Errorf("host dynamic loader not found under %s", strings.Join(hostLoaderPaths, ", "))
	}

	hostBin := filepath.Join(nodeRootPath, name)
	loaderArgs := []string{
		"--library-path",
		strings.Join(hostLibraryPaths, ":"),
		hostBin,
	}
	loaderArgs = append(loaderArgs, args...)
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()
	return exec.CommandContext(ctx, loader, loaderArgs...).CombinedOutput() // #nosec G204
}

// Name returns the checker identifier.
func (p *PackageChecker) Name() string { return "nvme-cli-version" }

// Priority returns the execution priority.
func (p *PackageChecker) Priority() int { return 20 }

// Run walks the default nvme-cli paths (same as gonvme), picks the first executable
// found under nodeRootPath, and runs it directly to get the version string.
func (p *PackageChecker) Run(_ context.Context) CheckResult {
	start := time.Now()

	// Walk the same default path list as gonvme.getPaths().
	resolved := ""
	for _, candidate := range nvmeDefaultPaths {
		hostPath := filepath.Join(nodeRootPath, candidate)
		info, err := statFile(hostPath)
		if err != nil {
			continue // not found — try next
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			continue // not an executable
		}
		resolved = candidate
		break
	}

	if resolved == "" {
		return CheckResult{
			Status:    Fail,
			CheckName: p.Name(),
			Message:   fmt.Sprintf("nvme-cli binary not found at any of: %s", strings.Join(nvmeDefaultPaths, ", ")),
			Remediation: fmt.Sprintf(
				"Install nvme-cli (>= %d.%d):\n  %s",
				minNvmeCliMajor, minNvmeCliMinor, p.osInfo.InstallCommand("nvme-cli"),
			),
			Priority: p.Priority(),
			Duration: time.Since(start),
		}
	}

	// Try executing the binary via the host dynamic loader.
	// This is the primary path and works on vanilla Kubernetes.
	out, execErr := p.cmdRunner(resolved, "version")
	if execErr == nil {
		major, minor, raw, parseErr := parseNvmeVersion(string(out))
		if parseErr != nil {
			return CheckResult{
				Status:    Fail,
				CheckName: p.Name(),
				Message:   fmt.Sprintf("Failed to parse nvme-cli version from output: %q", strings.TrimSpace(string(out))),
				Remediation: fmt.Sprintf(
					"Ensure nvme-cli (>= %d.%d) is installed:\n  %s",
					minNvmeCliMajor, minNvmeCliMinor, p.osInfo.InstallCommand("nvme-cli"),
				),
				Priority: p.Priority(),
				Duration: time.Since(start),
			}
		}
		return p.versionResult(resolved, major, minor, raw, start)
	}

	// Execution failed — this happens when SELinux or other security policies
	// prevent executing host binaries from hostPath mounts (e.g. OpenShift
	// with restricted SCCs). Fall back to reading the binary and extracting
	// the embedded version string.
	binaryPath := filepath.Join(nodeRootPath, resolved)
	major, minor, raw, readErr := readVersionFromBinary(binaryPath)
	if readErr == nil {
		return p.versionResult(resolved, major, minor, raw, start)
	}

	// Both approaches failed; report the original execution error.
	return CheckResult{
		Status:    Fail,
		CheckName: p.Name(),
		Message:   fmt.Sprintf("nvme-cli found at %s but failed to execute: %v", resolved, execErr),
		Remediation: fmt.Sprintf(
			"Ensure nvme-cli (>= %d.%d) is fully installed:\n  %s",
			minNvmeCliMajor, minNvmeCliMinor, p.osInfo.InstallCommand("nvme-cli"),
		),
		Priority: p.Priority(),
		Duration: time.Since(start),
	}
}

// versionResult builds a Pass or Fail CheckResult based on the parsed version.
func (p *PackageChecker) versionResult(path string, major, minor int, raw string, start time.Time) CheckResult {
	if major < minNvmeCliMajor || (major == minNvmeCliMajor && minor < minNvmeCliMinor) {
		return CheckResult{
			Status:    Fail,
			CheckName: p.Name(),
			Message:   fmt.Sprintf("nvme-cli version %s is below minimum required %d.%d", raw, minNvmeCliMajor, minNvmeCliMinor),
			Remediation: fmt.Sprintf(
				"Upgrade nvme-cli to >= %d.%d:\n  %s",
				minNvmeCliMajor, minNvmeCliMinor, p.osInfo.InstallCommand("nvme-cli"),
			),
			Priority: p.Priority(),
			Duration: time.Since(start),
		}
	}
	return CheckResult{
		Status:    Pass,
		CheckName: p.Name(),
		Message:   fmt.Sprintf("nvme-cli %s found at %s (meets minimum %d.%d)", raw, path, minNvmeCliMajor, minNvmeCliMinor),
		Priority:  p.Priority(),
		Duration:  time.Since(start),
	}
}

// readVersionFromBinary reads an nvme-cli binary and extracts the embedded
// version string without executing it. This handles environments where SELinux
// or other security policies prevent executing host binaries from hostPath
// mounts (e.g. OpenShift with restricted SCCs).
//
// Strategy:
//  1. Check for a pre-formatted "version X.Y" text pattern in the binary
//     (handles scripts and binaries that embed the full version line).
//  2. Confirm the binary contains "nvme" to verify identity, then search
//     for null-delimited two-component version strings (\x00X.Y\x00).
func readVersionFromBinary(path string) (major, minor int, raw string, err error) {
	data, err := readFile(path)
	if err != nil {
		return 0, 0, "", fmt.Errorf("cannot read binary: %w", err)
	}

	// Phase 1: look for a pre-formatted "version X.Y" in the data.
	// This matches "nvme version 2.16" but NOT the printf format "version %s".
	if m := versionRegex.FindSubmatch(data); len(m) >= 3 {
		maj, e1 := strconv.Atoi(string(m[1]))
		minor, e2 := strconv.Atoi(string(m[2]))
		if e1 == nil && e2 == nil {
			return maj, minor, fmt.Sprintf("%d.%d", maj, minor), nil
		}
	}

	// Phase 2: confirm the binary is nvme-related, then extract null-delimited
	// two-component version strings. Three-component versions (e.g. libnvme
	// "1.16.2") are naturally excluded because the char after the second
	// component is "." not "\x00".
	if !bytes.Contains(data, []byte("nvme")) {
		return 0, 0, "", fmt.Errorf("binary does not appear to be nvme-cli")
	}

	// First pass: prefer versions >= minNvmeCliMajor with context validation.
	// Context validation is required for the high-version first pass because
	// an old nvme-cli 1.x binary may contain libnvme or NVMe-spec embedded
	// version strings (e.g. \x002.0\x00) that do NOT belong to nvme-cli
	// itself. Without a proximity check, those would produce a false PASS.
	for _, m := range nvmeBinaryVersionRe.FindAllSubmatchIndex(data, -1) {
		maj, e1 := strconv.Atoi(string(data[m[2]:m[3]]))
		minor, e2 := strconv.Atoi(string(data[m[4]:m[5]]))
		if e1 != nil || e2 != nil {
			continue
		}
		if maj >= minNvmeCliMajor && versionNearContext(data, m[0]) {
			return maj, minor, fmt.Sprintf("%d.%d", maj, minor), nil
		}
	}

	// Second pass: return only versions below the minimum major (handles old
	// nvme-cli 1.x where no "version X.Y" text is present but the version IS
	// null-delimited). Versions at or above the minimum must have passed the
	// context check in the first pass; accepting them here would allow an
	// unrelated embedded 2.x or newer version to produce a false pass.
	for _, m := range nvmeBinaryVersionRe.FindAllSubmatch(data, -1) {
		maj, e1 := strconv.Atoi(string(m[1]))
		minor, e2 := strconv.Atoi(string(m[2]))
		if e1 != nil || e2 != nil || maj < 1 || maj >= minNvmeCliMajor {
			continue
		}
		return maj, minor, fmt.Sprintf("%d.%d", maj, minor), nil
	}

	return 0, 0, "", fmt.Errorf("version string not found in nvme-cli binary")
}

// parseNvmeVersion extracts major.minor from the nvme version output string.
func parseNvmeVersion(output string) (major, minor int, raw string, err error) {
	matches := versionRegex.FindStringSubmatch(output)
	if len(matches) < 3 {
		return 0, 0, "", fmt.Errorf("no version pattern found in %q", output)
	}

	major, err = strconv.Atoi(matches[1])
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid major version: %w", err)
	}
	minor, err = strconv.Atoi(matches[2])
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid minor version: %w", err)
	}
	raw = fmt.Sprintf("%d.%d", major, minor)
	return major, minor, raw, nil
}
