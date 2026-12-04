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

package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dell/gonvme"
	"github.com/dell/goscaleio"
	siotypes "github.com/dell/goscaleio/types/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetNVMeTargetNqnSnapshotReturnsCopy(t *testing.T) {
	svc := &service{
		nvmeTargetNqn: make(map[string]string),
	}

	svc.setNVMeTargetNqn("10.0.0.1", "nqn.original")

	snapshot := svc.getNVMeTargetNqnSnapshot()
	snapshot["10.0.0.1"] = "nqn.modified"
	snapshot["10.0.0.2"] = "nqn.new"

	live := svc.getNVMeTargetNqnSnapshot()
	if got := live["10.0.0.1"]; got != "nqn.original" {
		t.Fatalf("expected original value to remain unchanged, got %q", got)
	}
	if _, exists := live["10.0.0.2"]; exists {
		t.Fatalf("unexpected key from snapshot write leaked into live map")
	}
}

func TestSetAndSnapshotNVMeTargetNqnConcurrent(t *testing.T) {
	svc := &service{
		nvmeTargetNqn: make(map[string]string),
	}

	const (
		writers    = 24
		readers    = 24
		iterations = 1500
		keySpace   = 32
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var firstErr error
	var setErrOnce sync.Once
	recordErr := func(err error) {
		setErrOnce.Do(func() {
			firstErr = err
		})
	}

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(writerID int) {
			defer wg.Done()
			<-start
			for i := 0; i < iterations; i++ {
				portal := fmt.Sprintf("10.0.0.%d", i%keySpace)
				nqn := fmt.Sprintf("nqn.writer.%d.iter.%d", writerID, i)
				svc.setNVMeTargetNqn(portal, nqn)
			}
		}(w)
	}

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < iterations; i++ {
				snapshot := svc.getNVMeTargetNqnSnapshot()
				for portal, nqn := range snapshot {
					if portal == "" {
						recordErr(fmt.Errorf("snapshot contains empty portal key"))
						return
					}
					if nqn == "" {
						recordErr(fmt.Errorf("snapshot contains empty NQN value for portal %s", portal))
						return
					}
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("concurrent snapshot validation failed: %v", firstErr)
	}

	finalSnapshot := svc.getNVMeTargetNqnSnapshot()
	if len(finalSnapshot) == 0 {
		t.Fatalf("expected final snapshot to contain discovered targets")
	}
}

// TestBuildNGUID_ShortVolumeID verifies that a volumeID that is too short returns an error.
func TestBuildNGUID_ShortVolumeID(t *testing.T) {
	_, err := buildNGUID("tooshort", "abcdef1234567890ab")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "volumeID must be")
}

// TestBuildNGUID_ShortClusterID verifies that a clusterID that is too short returns an error.
func TestBuildNGUID_ShortClusterID(t *testing.T) {
	_, err := buildNGUID("abcdef1234567890", "abc")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "clusterID must be at least")
}

// TestConnectToNVMeTargets_AllFail verifies that when every target connection fails,
// an error is returned (exercises line 140 of nvme_utils.go).
func TestConnectToNVMeTargets_AllFail(t *testing.T) {
	mock := gonvme.NewMockNVMe(map[string]string{})
	gonvme.GONVMEMock.InduceTCPLoginError = true
	defer func() { gonvme.GONVMEMock.InduceTCPLoginError = false }()

	svc := &service{nvmeLib: mock}
	sys := &goscaleio.System{System: &siotypes.System{ID: "sys-1"}}

	targets := []gonvme.NVMeTarget{{Portal: "10.0.0.1:4420", TargetNqn: "nqn.test"}}
	err := svc.connectToNVMeTargets(sys, targets)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to any NVMe targets")
}

// TestConnectToNVMeTargets_EmptyTargets verifies that an empty target list returns an error
// (exercises the connected==false path with no iterations).
func TestConnectToNVMeTargets_EmptyTargets(t *testing.T) {
	mock := gonvme.NewMockNVMe(map[string]string{})
	svc := &service{nvmeLib: mock}
	sys := &goscaleio.System{System: &siotypes.System{ID: "sys-2"}}

	err := svc.connectToNVMeTargets(sys, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to any NVMe targets")
}

// TestDiscoverNVMeTargets_StorageError covers the getNVMETCPTargetsInfoFromStorage error path (lines 69-70).
func TestDiscoverNVMeTargets_StorageError(t *testing.T) {
	mock := gonvme.NewMockNVMe(map[string]string{})
	svc := &service{
		nvmeLib:       mock,
		nvmeTargetNqn: make(map[string]string),
	}
	cl, server := newNVMeStorageErrorClient(t)
	defer server.Close()
	sys := goscaleio.NewSystem(cl)
	sys.System = &siotypes.System{ID: "sys-disc"}
	_, err := svc.discoverNVMeTargets(sys)
	assert.Error(t, err)
}

// TestDiscoverAndConnectNVMeTargets_StorageError covers the discoverNVMeTargets error path (line 147).
func TestDiscoverAndConnectNVMeTargets_StorageError(t *testing.T) {
	mock := gonvme.NewMockNVMe(map[string]string{})
	svc := &service{
		nvmeLib:       mock,
		nvmeTargetNqn: make(map[string]string),
	}
	cl, server := newNVMeStorageErrorClient(t)
	defer server.Close()
	sys := goscaleio.NewSystem(cl)
	sys.System = &siotypes.System{ID: "sys-dac"}
	err := svc.discoverAndConnectNVMeTargets(sys)
	assert.Error(t, err)
}

func newNVMeStorageErrorClient(t *testing.T) (*goscaleio.Client, *httptest.Server) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"simulated storage error","httpStatusCode":500,"errorCode":500}`))
	}))

	client, err := goscaleio.NewClientWithArgs(server.URL, "4.0", 0, true, false, "")
	require.NoError(t, err)
	return client, server
}

// TestBuildNGUID_Success verifies a valid volumeID and clusterID produce the right NGUID.
func TestBuildNGUID_Success(t *testing.T) {
	// 16-hex volumeID and 10-hex clusterID
	nguid, err := buildNGUID("abcdef1234567890", "abcdef1234")
	require.NoError(t, err)
	assert.Len(t, nguid, nguidLen)
}
