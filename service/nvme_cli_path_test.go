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

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	csmlog "github.com/dell/csmlog"
	"github.com/dell/gobrick"
	"github.com/dell/gonvme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

// The canonical messages are spelled out so the three drivers' tests pin one contract.
const (
	nvmeCLITestGuidance = "configure nvmeCliPath (Helm value) or X_CSI_NVME_CLI_PATH in the CSM Operator node environment list."
	nvmeCLITestNode     = "worker-1"
	nvmeCLITestNS       = "vxflexos-test"
)

func nvmeCLIChroot(t *testing.T, rels ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, rel := range rels {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte("#!/bin/sh\n"), 0o755)) // #nosec G306 -- executable test fixture
	}
	return root
}

// nvmeCLILogBuffer is a concurrency-safe log sink: the event broadcaster logs from its own
// goroutine while the test reads.
type nvmeCLILogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *nvmeCLILogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *nvmeCLILogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func nvmeCLICaptureLogs(t *testing.T) *nvmeCLILogBuffer {
	t.Helper()
	buf := &nvmeCLILogBuffer{}
	originalFormat := os.Getenv("CSI_LOG_FORMAT")
	if originalFormat == "" {
		originalFormat = "json"
	}
	csmlog.SetFormat("json")
	csmlog.SetOutput(buf)
	t.Cleanup(func() {
		csmlog.SetFormat(originalFormat)
		csmlog.SetOutput(os.Stderr)
	})
	return buf
}

func nvmeCLILogEntries(_ *testing.T, buf *nvmeCLILogBuffer) []map[string]interface{} {
	var out []map[string]interface{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		e := map[string]interface{}{}
		if json.Unmarshal([]byte(line), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

func nvmeCLIFindLog(t *testing.T, buf *nvmeCLILogBuffer, msg string) map[string]interface{} {
	for _, e := range nvmeCLILogEntries(t, buf) {
		if e["msg"] == msg {
			return e
		}
	}
	return nil
}

// nvmeCLITestService builds a node-mode service whose NVMe clients are created by initConnectors.
func nvmeCLITestService(t *testing.T, mode, chroot, configured string) (*service, *fake.Clientset) {
	t.Helper()
	cs := fake.NewSimpleClientset()
	orig, origNS, origBroadcaster := nvmeCLIEventClientset, DriverNamespace, newNVMeCLIEventBroadcaster
	nvmeCLIEventClientset = func() kubernetes.Interface { return cs }
	DriverNamespace = nvmeCLITestNS
	// A test broadcaster drains without the production retry back-off.
	newNVMeCLIEventBroadcaster = func() record.EventBroadcaster {
		bc := record.NewBroadcasterForTests(0)
		t.Cleanup(bc.Shutdown)
		return bc
	}
	t.Cleanup(func() {
		nvmeCLIEventClientset, DriverNamespace, newNVMeCLIEventBroadcaster = orig, origNS, origBroadcaster
	})

	s := &service{mode: mode, opts: Opts{NodeChrootPath: chroot, NVMeCLIPath: configured, KubeNodeName: nvmeCLITestNode}}
	s.initConnectors()
	return s, cs
}

func nvmeCLIEvents(t *testing.T, cs *fake.Clientset) []corev1.Event {
	t.Helper()
	list, err := cs.CoreV1().Events(nvmeCLITestNS).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	return list.Items
}

// nvmeCLIWaitForEvents waits for the recorder's broadcaster to deliver want events.
func nvmeCLIWaitForEvents(t *testing.T, cs *fake.Clientset, want int) []corev1.Event {
	t.Helper()
	var events []corev1.Event
	require.Eventually(t, func() bool {
		events = nvmeCLIEvents(t, cs)
		return len(events) == want
	}, 5*time.Second, 5*time.Millisecond)
	return events
}

// nvmeCLIWaitForLog waits for the recorder's broadcaster to log msg, then returns the entry.
func nvmeCLIWaitForLog(t *testing.T, buf *nvmeCLILogBuffer, msg string) map[string]interface{} {
	t.Helper()
	var entry map[string]interface{}
	require.Eventually(t, func() bool {
		entry = nvmeCLIFindLog(t, buf, msg)
		return entry != nil
	}, 5*time.Second, 5*time.Millisecond, buf.String())
	return entry
}

func TestNVMeCLIPathEnvVar(t *testing.T) {
	assert.Equal(t, "X_CSI_NVME_CLI_PATH", EnvNVMeCLIPath)

	for _, tc := range []struct{ name, value, want string }{
		{"configured", "/opt/nvme-cli/nvme", "/opt/nvme-cli/nvme"},
		{"surrounding whitespace", "  /opt/nvme-cli/nvme ", "/opt/nvme-cli/nvme"},
		{"empty", "", ""},
		{"whitespace", "   ", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvNVMeCLIPath, tc.value)
			assert.Equal(t, tc.want, getNVMeCLIPath(context.Background()))
		})
	}
	t.Run("unset", func(t *testing.T) {
		t.Setenv(EnvNVMeCLIPath, "")
		require.NoError(t, os.Unsetenv(EnvNVMeCLIPath))
		assert.Equal(t, "", getNVMeCLIPath(context.Background()))
	})
}

func TestInitConnectorsPassesNVMeCLIPath(t *testing.T) {
	chroot := nvmeCLIChroot(t, "opt/nvme-cli/nvme")
	s, _ := nvmeCLITestService(t, "node", chroot, "/opt/nvme-cli/nvme")

	direct := s.nvmeLib.(*gonvme.NVMe).NVMeCLIResolution()
	assert.Equal(t, "/opt/nvme-cli/nvme", direct.ResolvedPath, "resolving under the chroot proves both options reached gonvme")
	assert.Equal(t, "configured", direct.Source)

	conn, ok := s.nvmeConnector.(*gobrick.NVMeConnector)
	assert.True(t, ok)
	assert.NotNil(t, conn)
}

func TestInitConnectorsWithoutNVMeCLIPathUsesDefaults(t *testing.T) {
	chroot := nvmeCLIChroot(t, "sbin/nvme")
	s, _ := nvmeCLITestService(t, "node", chroot, "")

	res := s.nvmeLib.(*gonvme.NVMe).NVMeCLIResolution()
	assert.Empty(t, res.ConfiguredPath)
	assert.Equal(t, "/sbin/nvme", res.ResolvedPath)
	assert.Equal(t, "default", res.Source)

	conn, ok := s.nvmeConnector.(*gobrick.NVMeConnector)
	assert.True(t, ok)
	assert.NotNil(t, conn)
}

func TestReportNVMeCLIResolution(t *testing.T) {
	t.Run("configured path resolves", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t, "opt/nvme"), "/opt/nvme")
		logs := nvmeCLICaptureLogs(t)

		s.reportNVMeCLIResolution(context.Background())

		e := nvmeCLIFindLog(t, logs, "NVMe-CLI binary resolved")
		if assert.NotNil(t, e, logs.String()) {
			assert.Equal(t, "info", e["level"])
			assert.Equal(t, "/opt/nvme", e["resolved_path"])
			assert.Equal(t, "configured", e["source"])
		}
		assert.Empty(t, nvmeCLIEvents(t, cs))
	})

	t.Run("configured path fails and default is used", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t, "usr/sbin/nvme"), "/opt/missing/nvme")
		logs := nvmeCLICaptureLogs(t)

		s.reportNVMeCLIResolution(context.Background())

		e := nvmeCLIFindLog(t, logs, "Configured NVMe-CLI path /opt/missing/nvme is not usable; using default path /usr/sbin/nvme")
		if assert.NotNil(t, e, logs.String()) {
			assert.Equal(t, "error", e["level"])
			assert.Equal(t, "default", e["source"])
			assert.Equal(t, "/usr/sbin/nvme", e["resolved_path"])
		}
		assert.Empty(t, nvmeCLIEvents(t, cs))
		assert.Equal(t, "/usr/sbin/nvme", s.nvmeLib.(*gonvme.NVMe).NVMeCommand, "subsequent NVMe operations use the default path")
	})

	t.Run("no binary found", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t), "/opt/nvme")
		logs := nvmeCLICaptureLogs(t)
		want := "nvme-cli binary not found. Paths checked: /opt/nvme, /sbin/nvme, /usr/sbin/nvme, /usr/local/sbin/nvme; " + nvmeCLITestGuidance

		s.reportNVMeCLIResolution(context.Background())

		e := nvmeCLIFindLog(t, logs, want)
		if assert.NotNil(t, e, logs.String()) {
			assert.Equal(t, "error", e["level"])
			assert.Equal(t, []interface{}{"/opt/nvme", "/sbin/nvme", "/usr/sbin/nvme", "/usr/local/sbin/nvme"}, e["paths_checked"])
		}
		events := nvmeCLIWaitForEvents(t, cs, 1)
		if assert.Len(t, events, 1) {
			ev := events[0]
			assert.Equal(t, corev1.EventTypeWarning, ev.Type)
			assert.Equal(t, "NVMeCLIBinaryNotFound", ev.Reason)
			assert.Equal(t, "csi-powerflex.node", ev.Source.Component)
			assert.Equal(t, nvmeCLITestNode, ev.Source.Host)
			assert.Equal(t, corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: nvmeCLITestNode, Namespace: nvmeCLITestNS}, ev.InvolvedObject)
			assert.Equal(t, nvmeCLITestNS, ev.Namespace)
			assert.Equal(t, want, ev.Message)
			assert.EqualValues(t, 1, ev.Count)
		}

		_, err := s.nvmeLib.GetSessions()
		assert.ErrorIs(t, err, gonvme.ErrNVMeCLIUnavailable, "NVMe operations return the descriptive unavailable error")
		s.reportNVMeCLIResolution(context.Background())
		assert.Len(t, nvmeCLIEvents(t, cs), 1, "the event is emitted once per pod startup")
	})

	t.Run("configured path hard rejected", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t, "sbin/nvme"), "bin/nvme")
		logs := nvmeCLICaptureLogs(t)
		want := "nvme-cli binary not found. Configured path rejected: Configured nvme-cli path must be an absolute path (starting with /); no default paths were tried; " + nvmeCLITestGuidance

		s.reportNVMeCLIResolution(context.Background())

		e := nvmeCLIFindLog(t, logs, want)
		if assert.NotNil(t, e, logs.String()) {
			assert.Equal(t, "error", e["level"])
			assert.Equal(t, true, e["hard_rejected"])
		}
		events := nvmeCLIWaitForEvents(t, cs, 1)
		if assert.Len(t, events, 1) {
			assert.Equal(t, want, events[0].Message)
		}
	})

	t.Run("controller mode emits nothing", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "controller", nvmeCLIChroot(t), "")

		s.reportNVMeCLIResolution(context.Background())

		assert.Empty(t, nvmeCLIEvents(t, cs))
	})

	t.Run("event create failure is non-fatal", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t), "")
		cs.PrependReactor("create", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("forbidden")
		})
		logs := nvmeCLICaptureLogs(t)

		assert.NotPanics(t, func() { s.reportNVMeCLIResolution(context.Background()) })

		e := nvmeCLIWaitForLog(t, logs, "Failed to emit NVMeCLIBinaryNotFound event: forbidden")
		assert.Equal(t, "warn", e["level"])
	})

	t.Run("event create is retried after a transient failure", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t), "")
		var mu sync.Mutex
		attempts := 0
		cs.PrependReactor("create", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			if attempts == 1 {
				return true, nil, errors.New("transient failure")
			}
			return false, nil, nil
		})

		s.reportNVMeCLIResolution(context.Background())

		assert.Len(t, nvmeCLIWaitForEvents(t, cs, 1), 1, "the recorder retries the create itself")
	})

	t.Run("no kubernetes client is non-fatal", func(t *testing.T) {
		s, _ := nvmeCLITestService(t, "node", nvmeCLIChroot(t), "")
		nvmeCLIEventClientset = func() kubernetes.Interface { return nil }
		logs := nvmeCLICaptureLogs(t)

		s.reportNVMeCLIResolution(context.Background())

		e := nvmeCLIFindLog(t, logs, "Failed to emit NVMeCLIBinaryNotFound event: kubernetes client unavailable")
		if assert.NotNil(t, e, logs.String()) {
			assert.Equal(t, "warn", e["level"])
		}
	})

	t.Run("non-gonvme client is ignored", func(t *testing.T) {
		s, cs := nvmeCLITestService(t, "node", nvmeCLIChroot(t), "")
		s.nvmeLib = gonvme.NewMockNVMe(nil)

		s.reportNVMeCLIResolution(context.Background())

		assert.Empty(t, nvmeCLIEvents(t, cs))
	})
}

// TestNVMeCLIEventClientsetDefault exercises the default nvmeCLIEventClientset lambda body (line 51).
func TestNVMeCLIEventClientsetDefault(t *testing.T) {
	// Save and restore originals.
	orig := nvmeCLIEventClientset
	t.Cleanup(func() { nvmeCLIEventClientset = orig })

	// Call the real default lambda — k8sutils.Clientset is nil in unit tests,
	// so we just verify the lambda is callable without panicking.
	result := nvmeCLIEventClientset()
	// result may be nil (expected in tests); the lambda body is now covered.
	_ = result
}

// TestNVMeCLIEventBroadcasterDefault exercises the default newNVMeCLIEventBroadcaster lambda (line 120).
func TestNVMeCLIEventBroadcasterDefault(t *testing.T) {
	orig := newNVMeCLIEventBroadcaster
	t.Cleanup(func() { newNVMeCLIEventBroadcaster = orig })

	b := newNVMeCLIEventBroadcaster()
	require.NotNil(t, b)
	b.Shutdown()
}

// TestNewNVMeCLIEventRecorder_NilClientset covers the errNVMeCLINoClient path (line 128).
func TestNewNVMeCLIEventRecorder_NilClientset(t *testing.T) {
	orig := nvmeCLIEventClientset
	nvmeCLIEventClientset = func() kubernetes.Interface { return nil }
	t.Cleanup(func() { nvmeCLIEventClientset = orig })

	_, err := newNVMeCLIEventRecorder("node1")
	assert.ErrorIs(t, err, errNVMeCLINoClient)
}

// TestNewNVMeCLIEventRecorder_Success exercises the success path of newNVMeCLIEventRecorder.
func TestNewNVMeCLIEventRecorder_Success(t *testing.T) {
	cs := fake.NewSimpleClientset()
	orig := nvmeCLIEventClientset
	nvmeCLIEventClientset = func() kubernetes.Interface { return cs }
	t.Cleanup(func() { nvmeCLIEventClientset = orig })

	rec, err := newNVMeCLIEventRecorder("node1")
	require.NoError(t, err)
	require.NotNil(t, rec)
}

func TestNVMeCLIDefaultCandidateLogIncludesSymlinkStatus(t *testing.T) {
	logs := nvmeCLICaptureLogs(t)
	_, _ = nvmeCLITestService(t, "node", nvmeCLIChroot(t, "sbin/nvme"), "")

	var candidate map[string]interface{}
	for _, entry := range nvmeCLILogEntries(t, logs) {
		if entry["path"] == "/sbin/nvme" && entry["source"] == "default" {
			candidate = entry
			break
		}
	}
	require.NotNil(t, candidate, logs.String())
	assert.Equal(t, false, candidate["is_symlink"])
}
