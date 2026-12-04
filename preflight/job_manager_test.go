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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestJobManager_JobSpec_RestartPolicyNever(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	assert.Equal(t, corev1.RestartPolicyNever, job.Spec.Template.Spec.RestartPolicy)
}

func TestJobManager_JobSpec_BackoffLimitZero(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	require.NotNil(t, job.Spec.BackoffLimit)
	assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
}

func TestJobManager_JobSpec_TargetsCorrectNode(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-02")

	assert.Equal(t, "worker-02", job.Spec.Template.Spec.NodeName)
}

func TestJobManager_JobSpec_HostPathMountsReadOnly(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	volumes := job.Spec.Template.Spec.Volumes
	// NFR-2: host root "/" must NOT be mounted. Only specific paths are exposed.
	expectedPaths := map[string]bool{
		"/sbin":           false,
		"/usr/sbin":       false,
		"/usr/local/sbin": false,
		"/lib64":          false,
		"/usr/lib64":      false,
		"/lib":            false,
		"/usr/lib":        false,
		"/etc/os-release": false,
		"/sys":            false,
		"/proc":           false,
	}

	for _, v := range volumes {
		if v.HostPath != nil {
			if v.HostPath.Path == "/" {
				t.Errorf("host root '/' must not be mounted (NFR-2 violation)")
			}
			expectedPaths[v.HostPath.Path] = true
		}
	}
	for path, found := range expectedPaths {
		assert.True(t, found, "expected hostPath volume for %s", path)
	}

	// These paths use HostPathDirectory to match the CSI PowerFlex driver node
	// DaemonSet (node.yaml in both Helm and Operator configs). The driver ships
	// with type: Directory for these paths and works on all supported
	// distributions, proving the paths exist on every CSM-supported OS.
	driverMatchedPaths := map[string]bool{
		"/usr/local/sbin": false,
		"/lib64":          false,
		"/usr/lib64":      false,
	}
	for _, v := range volumes {
		if v.HostPath == nil {
			continue
		}
		if _, matched := driverMatchedPaths[v.HostPath.Path]; matched {
			require.NotNil(t, v.HostPath.Type,
				"%s must have an explicit HostPath type matching the driver node DaemonSet", v.HostPath.Path)
			assert.Equal(t, corev1.HostPathDirectory, *v.HostPath.Type,
				"%s must use HostPathDirectory to match the CSI driver node DaemonSet", v.HostPath.Path)
			driverMatchedPaths[v.HostPath.Path] = true
		}
	}
	for path, seen := range driverMatchedPaths {
		assert.True(t, seen, "driver-matched hostPath volume for %s not found in spec", path)
	}

	container := job.Spec.Template.Spec.Containers[0]
	for _, vm := range container.VolumeMounts {
		if vm.Name == "tmp-dir" {
			// The /tmp emptyDir must be writable so the Go runtime and dynamic
			// loader can create temp files when ReadOnlyRootFilesystem is true.
			assert.False(t, vm.ReadOnly, "tmp-dir must be writable (required by ReadOnlyRootFilesystem)")
			continue
		}
		assert.True(t, vm.ReadOnly, "volume mount %s should be read-only", vm.Name)
	}
}

func TestJobManager_JobName_LongNode(t *testing.T) {
	// A 70-char node name would make "preflight-<name>" exceed 63 chars.
	longNode := "very-long-kubernetes-node-name-that-exceeds-dns-label-limit-01234"
	name := preflightJobName(longNode)
	assert.LessOrEqual(t, len(name), 63, "job name must not exceed 63 chars")
	assert.Contains(t, name, "preflight-", "job name should start with preflight-")
}

func TestJobManager_JobName_ShortNode(t *testing.T) {
	name := preflightJobName("worker-01")
	assert.Equal(t, "preflight-worker-01", name)
}

func TestJobManager_JobSpec_HasTTL(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")
	require.NotNil(t, job.Spec.TTLSecondsAfterFinished)
	assert.Greater(t, *job.Spec.TTLSecondsAfterFinished, int32(0))
}

func TestDeleteOptions_UsesBackgroundPropagation(t *testing.T) {
	options := deleteOptions()

	require.NotNil(t, options.PropagationPolicy)
	assert.Equal(t, metav1.DeletePropagationBackground, *options.PropagationPolicy)
}

func TestJobManager_JobSpec_UsesServiceAccount(t *testing.T) {
	jm := NewJobManager("test-image:latest", "my-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	assert.Equal(t, "my-sa", job.Spec.Template.Spec.ServiceAccountName)
}

func TestJobManager_JobSpec_PreflightModeEnvVar(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	container := job.Spec.Template.Spec.Containers[0]
	envMap := make(map[string]string)
	for _, e := range container.Env {
		envMap[e.Name] = e.Value
	}
	assert.Equal(t, "preflight", envMap["X_CSI_MODE"])
	assert.Equal(t, "worker-01", envMap["X_CSI_POWERFLEX_KUBE_NODE_NAME"])
	assert.Equal(t, "vxflexos", envMap["X_CSI_DRIVER_NAMESPACE"],
		"worker Job must receive X_CSI_DRIVER_NAMESPACE so EmitPreflightEvent targets the driver namespace")
}

func TestJobManager_JobSpec_UsesDriverImage(t *testing.T) {
	jm := NewJobManager("dellemc/csi-vxflexos:v2.16.0", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	assert.Equal(t, "dellemc/csi-vxflexos:v2.16.0", job.Spec.Template.Spec.Containers[0].Image)
}

func TestJobManager_JobSpec_PodSecurityContext(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	podSC := job.Spec.Template.Spec.SecurityContext
	require.NotNil(t, podSC, "pod-level SecurityContext must be set")

	require.NotNil(t, podSC.RunAsNonRoot)
	assert.True(t, *podSC.RunAsNonRoot, "pod must run as non-root")

	require.NotNil(t, podSC.RunAsUser)
	assert.Equal(t, preflightRunAsUser, *podSC.RunAsUser, "pod must use the preflight non-root UID")

	require.NotNil(t, podSC.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, podSC.SeccompProfile.Type,
		"pod must use RuntimeDefault seccomp profile")
}

func TestJobManager_JobSpec_ContainerSecurityContext(t *testing.T) {
	jm := NewJobManager("test-image:latest", "test-sa", "vxflexos")
	job := jm.BuildJobSpec("worker-01")

	csc := job.Spec.Template.Spec.Containers[0].SecurityContext
	require.NotNil(t, csc, "container-level SecurityContext must be set")

	require.NotNil(t, csc.Privileged)
	assert.False(t, *csc.Privileged, "container must not be privileged")

	require.NotNil(t, csc.AllowPrivilegeEscalation)
	assert.False(t, *csc.AllowPrivilegeEscalation, "container must not allow privilege escalation")

	require.NotNil(t, csc.ReadOnlyRootFilesystem)
	assert.True(t, *csc.ReadOnlyRootFilesystem, "container must use read-only root filesystem")

	require.NotNil(t, csc.RunAsNonRoot)
	assert.True(t, *csc.RunAsNonRoot, "container must run as non-root")

	require.NotNil(t, csc.Capabilities)
	assert.Contains(t, csc.Capabilities.Drop, corev1.Capability("ALL"),
		"container must drop ALL capabilities")
}
