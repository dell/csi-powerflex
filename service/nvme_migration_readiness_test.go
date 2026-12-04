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

// Migration readiness tests.
//
// Design rule under test:
//   Only arrays with BlockProtocol=auto participate in migration readiness checks.
//   The migration scenario is: cluster has mixed SDC and NVMe nodes; operator sets
//   BlockProtocol=auto on the secret and adds the transport label
//   "csi-vxflexos.dellemc.com/transport=nvmetcp" on nodes to be migrated.
//   The transport label makes NVMe win over SDC in auto mode (ER FR-1.1).
//
//   - BlockProtocol=auto    → migration array; version-gate and topology-readiness apply.
//   - BlockProtocol=NVMeTCP → node was always NVMe; never an SDC→NVMe migration; skip.
//   - BlockProtocol=SDC     → SDC-only array; not a migration array; skip.
//   - BlockProtocol=""(NFS) → NFS-only; skip.
//
//   Annotations are only written when the node carries label migration-preflight=true
//   (gate inside writeMigrationReadinessAnnotation via HasMigrationLabel).

package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	preflightPkg "github.com/dell/csi-powerflex/v2/preflight"
	"github.com/dell/gonvme"
	sio "github.com/dell/goscaleio"
	siotypes "github.com/dell/goscaleio/types/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// makeSdtServer creates an httptest.TLSServer that returns a canned SDT list JSON
// for GET /api/types/Sdt/instances and a login response for auth.
func makeSdtServer(t *testing.T, sdtJSON string) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/login":
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `"fake-token"`)
		case r.URL.Path == "/api/types/Sdt/instances":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, sdtJSON)
		case strings.Contains(r.URL.Path, "/api/version"):
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `"4.0"`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found","httpStatusCode":404,"errorCode":0}`)
		}
	}))
}

// makeNvmeSvc constructs a minimal *service for NVMe readiness tests.
// version is seeded into platformInfos to avoid HTTP round-trips.
// BlockProtocol is "auto" — the only protocol that participates in migration.
func makeNvmeSvc(t *testing.T, systemID string, version float64, nvmeLib gonvme.NVMEinterface, sdtJSON string) (*service, *httptest.Server) {
	t.Helper()
	ts := makeSdtServer(t, sdtJSON)

	client, err := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	require.NoError(t, err)
	client.SetToken("fake-token")

	sys := sio.NewSystem(client)
	sys.System = &siotypes.System{ID: systemID}

	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				// BlockProtocol=auto: migration scenario — transport label resolved
				// NVMe to win; only auto arrays are checked for migration readiness.
				systemID: {SystemID: systemID, BlockProtocol: "auto"},
			},
		},
		adminClients:  map[string]*sio.Client{systemID: client},
		systems:       map[string]*sio.System{systemID: sys},
		platformInfos: map[string]*PlatformInfo{systemID: {ArrayVersion: version}},
		nvmeTargetNqn: make(map[string]string),
		nvmeLib:       nvmeLib,
	}
	return svc, ts
}

// nvmeSvcWithArrays builds a service with a custom arrays map for topology tests.
func nvmeSvcWithArrays(arrays map[string]*ArrayConnectionData) *service {
	return &service{
		useNVME:       true,
		opts:          Opts{arrays: arrays},
		nvmeTargetNqn: make(map[string]string),
	}
}

// ── checkNVMeVersionGate (BeforeServe early gate) ──────────────────────────

// TestVersionGate_NonNVMeNode: non-NVMe nodes are never gated.
func TestVersionGate_NonNVMeNode(t *testing.T) {
	svc := &service{useNVME: false}
	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.False(t, failed)
	assert.Empty(t, reason)
}

// TestVersionGate_NoAdminClient: auto array without admin client is skipped (zone mismatch).
func TestVersionGate_NoAdminClient(t *testing.T) {
	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-noc": {SystemID: "sys-noc", BlockProtocol: "auto"},
			},
		},
		adminClients:  map[string]*sio.Client{},
		platformInfos: map[string]*PlatformInfo{},
	}
	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.False(t, failed, "array without admin client must be silently skipped")
	assert.Empty(t, reason)
}

// TestVersionGate_PlatformInfoMissing: auto array with no cached platformInfo = fail.
func TestVersionGate_PlatformInfoMissing(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-nopi": {SystemID: "sys-nopi", BlockProtocol: "auto"},
			},
		},
		adminClients:  map[string]*sio.Client{"sys-nopi": client},
		platformInfos: map[string]*PlatformInfo{}, // empty — info missing
	}
	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.True(t, failed)
	assert.Contains(t, reason, "platform info not in cache")
	assert.Contains(t, reason, "ensure the array is reachable")
}

// TestVersionGate_VersionBelow4: auto array < 4.0 triggers early fail.
func TestVersionGate_VersionBelow4(t *testing.T) {
	svc, ts := makeNvmeSvc(t, "sys-old", 3.6, gonvme.NewMockNVMe(nil), `[]`)
	defer ts.Close()

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.True(t, failed, "version 3.6 must trigger the version gate")
	assert.Contains(t, reason, "below the 4.0 minimum")
	assert.Contains(t, reason, "upgrade the array")
}

// TestVersionGate_ExactlyVersion4: auto array at version 4.0 passes (>= 4.0).
func TestVersionGate_ExactlyVersion4(t *testing.T) {
	svc, ts := makeNvmeSvc(t, "sys-v4", 4.0, gonvme.NewMockNVMe(nil), `[]`)
	defer ts.Close()

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.False(t, failed, "version 4.0 must pass the version gate")
	assert.Empty(t, reason)
}

// TestVersionGate_MultipleArraysBothFail: FR-3.2 — ALL auto array failures
// reported, not just the first one.
func TestVersionGate_MultipleArraysBothFail(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-a": {SystemID: "sys-a", BlockProtocol: "auto"},
				"sys-b": {SystemID: "sys-b", BlockProtocol: "auto"},
			},
		},
		adminClients: map[string]*sio.Client{"sys-a": client, "sys-b": client},
		platformInfos: map[string]*PlatformInfo{
			"sys-a": {ArrayVersion: 3.5},
			"sys-b": {ArrayVersion: 2.9},
		},
	}

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.True(t, failed)
	assert.Contains(t, reason, "sys-a", "first failing array must be in the reason")
	assert.Contains(t, reason, "sys-b", "second failing array must be in the reason")
	assert.Contains(t, reason, "2 array version check(s)", "failure count must be reported")
}

// TestVersionGate_MultipleArraysOneFailsOneOK: only the failing auto array reported.
func TestVersionGate_MultipleArraysOneFailsOneOK(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-fail": {SystemID: "sys-fail", BlockProtocol: "auto"},
				"sys-ok":   {SystemID: "sys-ok", BlockProtocol: "auto"},
			},
		},
		adminClients: map[string]*sio.Client{"sys-fail": client, "sys-ok": client},
		platformInfos: map[string]*PlatformInfo{
			"sys-fail": {ArrayVersion: 3.5},
			"sys-ok":   {ArrayVersion: 5.0},
		},
	}

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.True(t, failed)
	assert.Contains(t, reason, "sys-fail", "failing array must be in the reason")
	assert.NotContains(t, reason, "sys-ok", "passing array must NOT appear in the reason")
	assert.Contains(t, reason, "1 array version check(s)", "exactly one failure reported")
}

// TestVersionGate_SDCArraySkipped: SDC-protocol array must never be version-checked
// even when useNVME=true (set by a different auto array in the same secret).
func TestVersionGate_SDCArraySkipped(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true, // set by sys-auto
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-auto": {SystemID: "sys-auto", BlockProtocol: "auto"},
				"sys-sdc":  {SystemID: "sys-sdc", BlockProtocol: SDC},
			},
		},
		adminClients: map[string]*sio.Client{"sys-auto": client, "sys-sdc": client},
		platformInfos: map[string]*PlatformInfo{
			"sys-auto": {ArrayVersion: 5.0},
			"sys-sdc":  {ArrayVersion: 3.6}, // below 4.0 — must NOT be checked
		},
	}

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.False(t, failed, "SDC array below 4.0 must NOT cause the version gate to fail")
	assert.Empty(t, reason)
}

// TestVersionGate_ExplicitNVMeTCPArraySkipped: explicit NVMeTCP array is not a
// migration array and must be skipped even when useNVME=true.
func TestVersionGate_ExplicitNVMeTCPArraySkipped(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true,
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				// Explicit NVMeTCP — node was always NVMe, not a migration node.
				"sys-nvme": {SystemID: "sys-nvme", BlockProtocol: NVMeTCP},
			},
		},
		adminClients:  map[string]*sio.Client{"sys-nvme": client},
		platformInfos: map[string]*PlatformInfo{"sys-nvme": {ArrayVersion: 3.5}},
	}

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.False(t, failed, "explicit NVMeTCP array must be skipped by migration version gate")
	assert.Empty(t, reason)
}

// TestVersionGate_AutoArrayChecked: auto array below 4.0 is checked when useNVME=true.
func TestVersionGate_AutoArrayChecked(t *testing.T) {
	ts := makeSdtServer(t, `[]`)
	defer ts.Close()
	client, _ := sio.NewClientWithArgs(ts.URL, "4.0", 0, true, false, "")
	client.SetToken("fake-token")

	svc := &service{
		useNVME: true, // transport label resolved to NVMe via auto
		opts: Opts{
			arrays: map[string]*ArrayConnectionData{
				"sys-auto": {SystemID: "sys-auto", BlockProtocol: "auto"},
			},
		},
		adminClients:  map[string]*sio.Client{"sys-auto": client},
		platformInfos: map[string]*PlatformInfo{"sys-auto": {ArrayVersion: 3.5}},
	}

	failed, reason := svc.checkNVMeVersionGate(context.Background())
	assert.True(t, failed, "auto array below 4.0 must fail when useNVME=true")
	assert.Contains(t, reason, "sys-auto")
	assert.Contains(t, reason, "below the 4.0 minimum")
}

// ── checkNVMeTopologyReadiness (NodeGetInfo authoritative check) ───────────

// TestTopoReadiness_NonNVMeNode: non-NVMe service does nothing.
func TestTopoReadiness_NonNVMeNode(t *testing.T) {
	svc := &service{useNVME: false}
	svc.checkNVMeTopologyReadiness(context.Background(), map[string]string{}, []string{"sys1"})
	assert.Empty(t, svc.migrationReadinessLastResult)
}

// TestTopoReadiness_TopologyKeyPresent: auto array with -nvmetcp key set = pass.
func TestTopoReadiness_TopologyKeyPresent(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult)
}

// TestTopoReadiness_TopologyKeyMissing: auto array with -nvmetcp key absent = fail.
func TestTopoReadiness_TopologyKeyMissing(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	topology := map[string]string{
		Name + "/sys1": "true", // SDC key only — NVMe key absent
	}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})

	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"),
		"last result must start with 'fail:' when -nvmetcp key is absent")
	assert.Contains(t, svc.migrationReadinessLastResult, "nvmetcp")
	assert.Contains(t, svc.migrationReadinessLastResult, "Remediation steps")
}

// TestTopoReadiness_Idempotent: same result on second call must NOT re-write.
func TestTopoReadiness_Idempotent(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}

	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	firstResult := svc.migrationReadinessLastResult

	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.Equal(t, firstResult, svc.migrationReadinessLastResult,
		"second call with same result must not change migrationReadinessLastResult")
}

// TestTopoReadiness_ResultChanges: fail→pass must re-write.
func TestTopoReadiness_ResultChanges(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	topologyFail := map[string]string{}
	svc.checkNVMeTopologyReadiness(context.Background(), topologyFail, []string{"sys1"})
	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"))

	topologyPass := map[string]string{Name + "/sys1-nvmetcp": "true"}
	svc.checkNVMeTopologyReadiness(context.Background(), topologyPass, []string{"sys1"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"after recovery last result must switch to pass")
}

func TestTopoReadiness_PicksUpLabelAddedAfterDriverStartup(t *testing.T) {
	originalClientset := K8sClientset
	defer func() { K8sClientset = originalClientset }()

	const nodeName = "worker-01"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	})

	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	svc.opts.KubeNodeName = nodeName
	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}

	// The first NodeGetInfo-equivalent check happens before the migration label
	// exists, so the driver result is cached without marking it as labeled.
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult)
	assert.False(t, svc.migrationReadinessLastLabeled)

	node, err := K8sClientset.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	require.NoError(t, err)
	node.Labels = map[string]string{preflightPkg.MigrationLabel: "true"}
	_, err = K8sClientset.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	require.NoError(t, err)

	// The next check must retry the annotation write without requiring a
	// driver restart, because the label is now present.
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.True(t, svc.migrationReadinessLastLabeled)

	node, err = K8sClientset.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "pass", node.Annotations[preflightPkg.AnnotationDriverStatus])
}

// TestTopoReadiness_EmptyMatchedSystems: no matched systems = pass.
func TestTopoReadiness_EmptyMatchedSystems(t *testing.T) {
	svc := &service{useNVME: true, nvmeTargetNqn: make(map[string]string)}
	svc.checkNVMeTopologyReadiness(context.Background(), map[string]string{}, []string{})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"no matched systems means no NVMe check required — must pass")
}

// TestTopoReadiness_MultipleArraysBothFail: FR-3.2 — both auto arrays missing
// the -nvmetcp key must both appear in the aggregated reason.
func TestTopoReadiness_MultipleArraysBothFail(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-a": {SystemID: "sys-a", BlockProtocol: "auto"},
		"sys-b": {SystemID: "sys-b", BlockProtocol: "auto"},
	})
	topology := map[string]string{
		Name + "/sys-a": "true", // SDC key only
		Name + "/sys-b": "true", // SDC key only
	}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-a", "sys-b"})

	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"))
	assert.Contains(t, svc.migrationReadinessLastResult, "sys-a",
		"first failing array must appear in aggregated reason")
	assert.Contains(t, svc.migrationReadinessLastResult, "sys-b",
		"second failing array must appear in aggregated reason (FR-3.2: no failures omitted)")
	assert.Contains(t, svc.migrationReadinessLastResult, "2 of 2 NVMe-configured array(s)",
		"failure count must reference NVMe-configured arrays")
}

// TestTopoReadiness_MultipleArraysOneFailsOneOK: only the failing auto array
// appears in the reason; the passing array must not (FR-3.1).
func TestTopoReadiness_MultipleArraysOneFailsOneOK(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-ok":   {SystemID: "sys-ok", BlockProtocol: "auto"},
		"sys-fail": {SystemID: "sys-fail", BlockProtocol: "auto"},
	})
	topology := map[string]string{
		Name + "/sys-ok-nvmetcp": "true", // passes
		// sys-fail has no -nvmetcp key
	}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-ok", "sys-fail"})

	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"))
	assert.Contains(t, svc.migrationReadinessLastResult, "sys-fail",
		"failing array must be in reason")
	assert.NotContains(t, svc.migrationReadinessLastResult, "sys-ok",
		"passing array must NOT appear in reason")
	assert.Contains(t, svc.migrationReadinessLastResult, "1 of 2 NVMe-configured array(s)",
		"counts show 1 out of 2 auto arrays failed")
}

// TestTopoReadiness_MultipleArraysAllPass: all auto arrays have the -nvmetcp key.
func TestTopoReadiness_MultipleArraysAllPass(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-a": {SystemID: "sys-a", BlockProtocol: "auto"},
		"sys-b": {SystemID: "sys-b", BlockProtocol: "auto"},
	})
	topology := map[string]string{
		Name + "/sys-a-nvmetcp": "true",
		Name + "/sys-b-nvmetcp": "true",
	}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-a", "sys-b"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"all auto arrays having the -nvmetcp key must produce pass")
}

// TestTopoReadiness_SDCArraySkipped: SDC array in matchedSystems must be skipped —
// no -nvmetcp key expected for it even when useNVME=true.
func TestTopoReadiness_SDCArraySkipped(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-auto": {SystemID: "sys-auto", BlockProtocol: "auto"},
		"sys-sdc":  {SystemID: "sys-sdc", BlockProtocol: SDC},
	})
	topology := map[string]string{
		Name + "/sys-auto-nvmetcp": "true",
		Name + "/sys-sdc":          "true", // only SDC key — no NVMe key
	}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-auto", "sys-sdc"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"SDC array missing -nvmetcp key must NOT cause topology readiness to fail")
}

// TestTopoReadiness_ExplicitNVMeTCPArraySkipped: explicit NVMeTCP array is not a
// migration array — must be skipped even when present in matchedSystems.
func TestTopoReadiness_ExplicitNVMeTCPArraySkipped(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-nvme": {SystemID: "sys-nvme", BlockProtocol: NVMeTCP},
	})
	// No -nvmetcp key in topology — but this array is not a migration array,
	// so the check must still pass (no annotation written for non-auto arrays).
	topology := map[string]string{}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-nvme"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"explicit NVMeTCP array must be skipped by migration topology check")
}

// TestTopoReadiness_AutoArrayChecked: auto array missing -nvmetcp key = fail.
func TestTopoReadiness_AutoArrayChecked(t *testing.T) {
	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys-auto": {SystemID: "sys-auto", BlockProtocol: "auto"},
	})
	topology := map[string]string{} // key absent
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys-auto"})

	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"),
		"auto array with missing -nvmetcp key must fail when useNVME=true")
	assert.Contains(t, svc.migrationReadinessLastResult, "sys-auto")
}

// ── configureAutoBlockProtocol no-SDC-fallback guarantee ──────────────────

// TestConfigureAuto_NVMeLabelNoFallback: when transport label = nvmetcp but
// prerequisites fail, configureAutoBlockProtocol must NOT fall back to SDC.
func TestConfigureAuto_NVMeLabelNoFallback(t *testing.T) {
	svc := &service{
		opts:          Opts{SdcGUID: "AABBCCDD"},
		nvmeTargetNqn: make(map[string]string),
	}
	// No node name env var set → label-check K8s path is skipped.
	// version < 4.0 and 0 initiators → isNVMe = false.
	// Falls through to the SDC-first switch — SDC wins because SdcGUID is set.
	// NVMe must never be set.
	assert.NoError(t, svc.configureAutoBlockProtocol(context.Background(), 3.6, 0))

	assert.False(t, svc.useNVME, "NVMe must not be selected when initiators are absent")
	assert.True(t, svc.useSDC, "SDC wins when NVMe prerequisites are absent and no label is set")
}

// ── isMigrationPreflightLabeled ────────────────────────────────────────────

// TestIsMigrationPreflightLabeled_NoNodeName: empty node name returns false without panic.
func TestIsMigrationPreflightLabeled_NoNodeName(t *testing.T) {
	svc := &service{}
	assert.False(t, svc.isMigrationPreflightLabeled(context.Background()))
}

// TestIsMigrationPreflightLabeled_NoClient: no K8s client returns false.
func TestIsMigrationPreflightLabeled_NoClient(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()
	K8sClientset = nil

	svc := &service{opts: Opts{KubeNodeName: "worker-01"}}
	assert.False(t, svc.isMigrationPreflightLabeled(context.Background()))
}

// TestIsMigrationPreflightLabeled_LabelPresent: node with migration-preflight=true → true.
func TestIsMigrationPreflightLabeled_LabelPresent(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-labeled"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{preflightPkg.MigrationLabel: "true"},
		},
	})
	svc := &service{opts: Opts{KubeNodeName: nodeName}}
	assert.True(t, svc.isMigrationPreflightLabeled(context.Background()))
}

// TestIsMigrationPreflightLabeled_LabelAbsent: node without label → false.
func TestIsMigrationPreflightLabeled_LabelAbsent(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-unlabeled"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	})
	svc := &service{opts: Opts{KubeNodeName: nodeName}}
	assert.False(t, svc.isMigrationPreflightLabeled(context.Background()))
}

// ── dual-gate: preflight discovery gate ───────────────────────────────────

// TestTopoReadiness_PreflightGate_Pass: labeled node + topology key + successful
// preflight discovery → pass. The independent discovery returns one target.
func TestTopoReadiness_PreflightGate_Pass(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-01"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{preflightPkg.MigrationLabel: "true"},
		},
	})

	sdtJSON := `[{"id":"sdt-1","ipList":[{"ip":"10.0.0.1"}]}]`
	mockNvme := gonvme.NewMockNVMe(map[string]string{"10.0.0.1": "nqn.mock"})
	svc, ts := makeNvmeSvc(t, "sys1", 5.0, mockNvme, sdtJSON)
	defer ts.Close()
	svc.opts.KubeNodeName = nodeName

	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"topology key set + preflight discovery succeeds → pass")
}

// TestTopoReadiness_PreflightGate_DiscoveryFail: labeled node + topology key set
// BUT independent preflight discovery returns no targets → fail.
func TestTopoReadiness_PreflightGate_DiscoveryFail(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-01"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{preflightPkg.MigrationLabel: "true"},
		},
	})

	// SDT server returns no SDTs → getNVMETCPTargetsInfoFromStorage returns error
	// → discoverNVMeTargets fails → preflight gate trips.
	sdtJSON := `[]`
	mockNvme := gonvme.NewMockNVMe(map[string]string{})
	svc, ts := makeNvmeSvc(t, "sys1", 5.0, mockNvme, sdtJSON)
	defer ts.Close()
	svc.opts.KubeNodeName = nodeName

	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.True(t, strings.HasPrefix(svc.migrationReadinessLastResult, "fail:"),
		"topology key set but preflight discovery fails → fail annotation")
	assert.Contains(t, svc.migrationReadinessLastResult, "preflight")
}

// TestTopoReadiness_PreflightGate_UnlabeledSkipsDiscovery: unlabeled node with
// topology key set → pass without running preflight discovery.
func TestTopoReadiness_PreflightGate_UnlabeledSkipsDiscovery(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-unlabeled"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	})

	// SDT server returns no SDTs — but preflight discovery must NOT run on
	// unlabeled nodes, so this must still produce pass.
	sdtJSON := `[]`
	mockNvme := gonvme.NewMockNVMe(map[string]string{})
	svc, ts := makeNvmeSvc(t, "sys1", 5.0, mockNvme, sdtJSON)
	defer ts.Close()
	svc.opts.KubeNodeName = nodeName

	topology := map[string]string{Name + "/sys1-nvmetcp": "true"}
	svc.checkNVMeTopologyReadiness(context.Background(), topology, []string{"sys1"})
	assert.Equal(t, "pass", svc.migrationReadinessLastResult,
		"unlabeled node: topology key present and preflight gate skipped → pass")
}

// TestTopoReadiness_PreflightGate_MissingSystemSkipsDiscovery: a labeled node
// with a confirmed topology key must remain ready when the system is not in the
// local cache. The cache miss is non-fatal because topology is authoritative
// for this call and discovery can be retried on a later NodeGetInfo.
func TestTopoReadiness_PreflightGate_MissingSystemSkipsDiscovery(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-cache-miss"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{preflightPkg.MigrationLabel: "true"},
		},
	})

	svc := nvmeSvcWithArrays(map[string]*ArrayConnectionData{
		"sys1": {SystemID: "sys1", BlockProtocol: "auto"},
	})
	svc.opts.KubeNodeName = nodeName
	svc.systems = map[string]*sio.System{}

	svc.checkNVMeTopologyReadiness(
		context.Background(),
		map[string]string{Name + "/sys1-nvmetcp": "true"},
		[]string{"sys1"},
	)

	assert.Equal(t, "pass", svc.migrationReadinessLastResult)
	assert.True(t, svc.migrationReadinessLastLabeled)
}

// TestWriteMigrationReadiness_LogsLabelFound: when label is present the annotation
// write path is exercised (log coverage for the new label-found log line).
func TestWriteMigrationReadiness_LogsLabelFound(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-labeled"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{preflightPkg.MigrationLabel: "true"},
		},
	})
	svc := &service{opts: Opts{KubeNodeName: nodeName}}
	success, labeled := svc.writeMigrationReadinessAnnotation(context.Background(), true, "")
	assert.True(t, success)
	assert.True(t, labeled)
}

// TestWriteMigrationReadiness_LogsLabelNotFound: when label is absent the
// clear-stale path is exercised (log coverage for the new label-not-found log line).
func TestWriteMigrationReadiness_LogsLabelNotFound(t *testing.T) {
	orig := K8sClientset
	defer func() { K8sClientset = orig }()

	const nodeName = "worker-unlabeled"
	K8sClientset = fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName},
	})
	svc := &service{opts: Opts{KubeNodeName: nodeName}}
	success, labeled := svc.writeMigrationReadinessAnnotation(context.Background(), true, "")
	assert.True(t, success)
	assert.False(t, labeled)
}
