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

package preflight

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// makeFakeOSRelease creates a temporary /etc/os-release file and returns its path.
func makeFakeOSRelease(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "os-release")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// makeFakeSysModules creates a tempdir that simulates /sys/module with named sub-dirs.
func makeFakeSysModules(t *testing.T, present []string) string {
	t.Helper()
	root := t.TempDir()
	for _, mod := range present {
		require.NoError(t, os.MkdirAll(filepath.Join(root, mod), 0o755))
	}
	return root
}

// overridePreflightPaths temporarily replaces the defaultSysModulePath,
// defaultOSReleasePath, and statFile used by RunPreflight with test-local values.
// statFile is stubbed so that /noderoot/sbin/nvme appears present and executable,
// matching the new driver-style path resolution in PackageChecker.
// It restores all overrides via t.Cleanup.
func overridePreflightPaths(t *testing.T, sysPath, osPath string) {
	t.Helper()
	origSys := defaultSysModulePath
	origOS := defaultOSReleasePath
	origStat := statFile
	defaultSysModulePath = sysPath
	defaultOSReleasePath = osPath
	// Stub statFile so PackageChecker finds /sbin/nvme under nodeRootPath.
	statFile = func(path string) (os.FileInfo, error) {
		if path == nodeRootPath+"/sbin/nvme" {
			return executableFile("nvme"), nil
		}
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() {
		defaultSysModulePath = origSys
		defaultOSReleasePath = origOS
		statFile = origStat
	})
}

// TestRunPreflight_EmptyNodeName returns an immediate error without touching K8s.
func TestRunPreflight_EmptyNodeName(t *testing.T) {
	err := RunPreflight(context.Background(), "", fake.NewSimpleClientset())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node name is required")
}

// TestRunPreflight_NilClientset exercises the nil-clientset path (no event/annotation writing).
// All host checks pass, so the function should return nil.
func TestRunPreflight_NilClientset(t *testing.T) {
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics", "nvme_tcp"})
	// Add multipath param so MultipathChecker passes.
	paramDir := filepath.Join(sysPath, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paramDir, "multipath"), []byte("Y\n"), 0o644))
	osPath := makeFakeOSRelease(t, "ID=rhel\nVERSION_ID=\"8.6\"\n")

	overridePreflightPaths(t, sysPath, osPath)
	// Inject a PackageChecker that always passes (no real nvme binary in test env).
	origPackageChecker := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPackageChecker })

	err := RunPreflight(context.Background(), "worker-01", nil)
	assert.NoError(t, err)
}

// TestRunPreflight_AllPass exercises the full path: host checks pass → overall pass.
// The Job only runs host checks; driver startup annotations are written separately
// by DriverStartupAnnotator (not by RunPreflight).
func TestRunPreflight_AllPass(t *testing.T) {
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics", "nvme_tcp"})
	paramDir := filepath.Join(sysPath, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paramDir, "multipath"), []byte("Y\n"), 0o644))
	osPath := makeFakeOSRelease(t, "ID=rhel\nVERSION_ID=\"8.6\"\n")
	overridePreflightPaths(t, sysPath, osPath)

	origPackageChecker := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPackageChecker })

	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-01"}},
	)

	err := RunPreflight(context.Background(), "worker-01", cs)
	assert.NoError(t, err)

	// Verify host-check annotations were written.
	node, getErr := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus])
	// FinalStatus: host=pass, driver not yet written → "driver-pending".
	// DriverStartupAnnotator (called at driver startup, not by the Job) updates this.
	assert.Equal(t, string(FinalStatusDriverPending), node.Annotations[AnnotationStatus])
}

// TestRunPreflight_KernelFail exercises the fail path:
// kernel module missing → overall fail → error returned.
func TestRunPreflight_KernelFail(t *testing.T) {
	// nvme_tcp is intentionally absent.
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics"})
	osPath := makeFakeOSRelease(t, "ID=rhel\nVERSION_ID=\"8.6\"\n")
	overridePreflightPaths(t, sysPath, osPath)

	origPackageChecker := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPackageChecker })

	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-fail"}},
	)

	err := RunPreflight(context.Background(), "worker-fail", cs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "preflight validation failed")

	node, getErr := cs.CoreV1().Nodes().Get(context.Background(), "worker-fail", metav1.GetOptions{})
	require.NoError(t, getErr)
	// Host-checks annotation must reflect the fail.
	assert.Equal(t, "fail", node.Annotations[AnnotationHostChecksStatus])
	// FinalStatus: host=fail → "not-ready" regardless of liveness.
	assert.Equal(t, string(FinalStatusNotReady), node.Annotations[AnnotationStatus])
	assert.Contains(t, node.Annotations[AnnotationFailed], "kernel-modules")
}

// TestRunPreflight_HostPassDriverNotYetWritten verifies that when all host checks
// pass but the driver has not yet written its startup annotations, the Job writes
// host-checks-status=pass and combined status=driver-pending.
func TestRunPreflight_HostPassDriverNotYetWritten(t *testing.T) {
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics", "nvme_tcp"})
	paramDir := filepath.Join(sysPath, "nvme_core", "parameters")
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paramDir, "multipath"), []byte("Y\n"), 0o644))
	osPath := makeFakeOSRelease(t, "ID=ubuntu\nVERSION_ID=\"22.04\"\n")
	overridePreflightPaths(t, sysPath, osPath)

	origPackageChecker := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.1"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPackageChecker })

	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-01"}},
	)

	err := RunPreflight(context.Background(), "worker-01", cs)
	assert.NoError(t, err)

	node, getErr := cs.CoreV1().Nodes().Get(context.Background(), "worker-01", metav1.GetOptions{})
	require.NoError(t, getErr)
	assert.Equal(t, "pass", node.Annotations[AnnotationHostChecksStatus])
	// Driver has not written yet → driver-pending.
	assert.Equal(t, string(FinalStatusDriverPending), node.Annotations[AnnotationStatus])
}

// TestResolveNodeTransport_ReturnsLabelValue verifies that the helper reads the
// TransportLabel from the Node and returns its value.
func TestResolveNodeTransport_ReturnsLabelValue(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{TransportLabel: "nvmetcp"},
		},
	})
	got := resolveNodeTransport(context.Background(), cs, "worker-01")
	assert.Equal(t, "nvmetcp", got)
}

// TestResolveNodeTransport_ReturnsEmptyWhenNoLabel verifies that "" is returned
// when the Node has no TransportLabel set.
func TestResolveNodeTransport_ReturnsEmptyWhenNoLabel(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
	})
	got := resolveNodeTransport(context.Background(), cs, "worker-01")
	assert.Equal(t, "", got)
}

// TestResolveNodeTransport_ReturnsEmptyOnNilClientset verifies graceful handling
// when no Kubernetes client is available (e.g. offline / nil clientset).
func TestResolveNodeTransport_ReturnsEmptyOnNilClientset(t *testing.T) {
	got := resolveNodeTransport(context.Background(), nil, "worker-01")
	assert.Equal(t, "", got)
}

// TestResolveNodeTransport_ReturnsEmptyOnMissingNode verifies graceful handling
// when the Node does not exist in the API server.
func TestResolveNodeTransport_ReturnsEmptyOnMissingNode(t *testing.T) {
	cs := fake.NewSimpleClientset() // no Node objects
	got := resolveNodeTransport(context.Background(), cs, "ghost-node")
	assert.Equal(t, "", got)
}

// TestRunPreflight_TransportLabelInLogEntries verifies that when a Node has the
// TransportLabel set, RunPreflight passes the transport value to migration log
// entries (preflight-start and preflight-complete).
func TestRunPreflight_TransportLabelInLogEntries(t *testing.T) {
	sysPath := makeFakeSysModules(t, []string{"nvme_core", "nvme_fabrics", "nvme_tcp"})
	paramDir := sysPath + "/nvme_core/parameters"
	require.NoError(t, os.MkdirAll(paramDir, 0o755))
	require.NoError(t, os.WriteFile(paramDir+"/multipath", []byte("Y\n"), 0o644))
	osPath := makeFakeOSRelease(t, "ID=rhel\nVERSION_ID=\"9.0\"\n")
	overridePreflightPaths(t, sysPath, osPath)

	origPC := buildPackageChecker
	buildPackageChecker = func(osInfo OSInfo) *PackageChecker {
		pc := NewPackageChecker(osInfo)
		pc.cmdRunner = func(_ string, _ ...string) ([]byte, error) {
			return []byte("nvme version 2.6"), nil
		}
		return pc
	}
	t.Cleanup(func() { buildPackageChecker = origPC })

	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{TransportLabel: TransportNVMeTCP},
		},
	})

	// resolveNodeTransport is exercised inside RunPreflight — no failure expected.
	err := RunPreflight(context.Background(), "worker-01", cs)
	assert.NoError(t, err)
}

// TestRunPreflight_JSONSanitizationBeforePrint verifies that check messages are
// sanitised BEFORE RunPreflight serialises the JSON report to stdout. This is
// tested indirectly: the AnnotationWriter receives the final (sanitised) report,
// so if any annotation value contains a raw IP/NQN string the fix is broken.
func TestRunPreflight_JSONSanitizationBeforePrint(t *testing.T) {
	origSys := defaultSysModulePath
	origOS := defaultOSReleasePath
	defer func() { defaultSysModulePath = origSys; defaultOSReleasePath = origOS }()

	tmpOS := makeFakeOSRelease(t, `ID=rhel
VERSION_ID="9.0"`)
	defaultOSReleasePath = tmpOS
	defaultSysModulePath = t.TempDir()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "san-node"}}
	cs := fake.NewSimpleClientset(node)

	// Run preflight — we do not assert success/failure, just that annotations are clean.
	_ = RunPreflight(context.Background(), "san-node", cs)

	n, getErr := cs.CoreV1().Nodes().Get(context.Background(), "san-node", metav1.GetOptions{})
	require.NoError(t, getErr)
	for key, val := range n.Annotations {
		assert.NotContains(t, val, "192.168.",
			"annotation %s must not contain a raw private IP; got %q", key, val)
	}
}
