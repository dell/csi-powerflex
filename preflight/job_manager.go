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
	"crypto/sha256"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxJobNameLen is the maximum length of a Kubernetes Job name (DNS label limit).
const maxJobNameLen = 63

// preflightRunAsUser is a non-root UID used by the preflight worker container.
// The preflight process only reads host-mounted paths and talks to the
// Kubernetes API, so it does not require root. Using a fixed non-root UID
// satisfies OpenShift's MustRunAsNonRoot SCC constraint and is a no-op on
// vanilla Kubernetes (the container simply runs as this UID instead of root).
const preflightRunAsUser = int64(10001)

// defaultTTLSeconds is how long a completed/failed preflight Job is retained
// before automatic garbage collection. Set to 1 hour so logs are still
// accessible immediately after the run while avoiding orphan accumulation.
const defaultTTLSeconds = int32(3600)

// defaultActiveDeadlineSeconds is the hard wall-clock limit for the preflight
// worker Job. It starts counting from when the Job is created, NOT from when
// the container starts executing — it therefore includes pod scheduling and
// image-pull time. On a cold node pulling the driver image for the first time,
// the pull alone can exceed 60 s. 300 s provides enough headroom for a cold
// pull plus the actual checks (which complete in < 1 s on a healthy node).
// Individual check timeouts (cmdTimeout = 15 s) still bound hung binaries;
// this deadline is only the outer safety net for the whole Job.
const defaultActiveDeadlineSeconds = int64(300)

// JobManager creates one-shot preflight Job specs for target nodes.
type JobManager struct {
	image          string
	serviceAccount string
	namespace      string
}

// NewJobManager creates a manager that builds preflight Jobs using the given driver image.
func NewJobManager(image, serviceAccount, namespace string) *JobManager {
	return &JobManager{
		image:          image,
		serviceAccount: serviceAccount,
		namespace:      namespace,
	}
}

// preflightJobName returns a DNS-label-safe Job name for the given node.
// Job names must be <= 63 characters. When "preflight-<nodeName>" exceeds
// that limit the node name is replaced by its first 8 chars + a 6-char hash
// suffix so the name is still recognisable yet guaranteed to fit.
func preflightJobName(nodeName string) string {
	full := fmt.Sprintf("preflight-%s", nodeName)
	if len(full) <= maxJobNameLen {
		return full
	}
	// Hash the full node name for a stable, collision-resistant short suffix.
	h := fmt.Sprintf("%x", sha256.Sum256([]byte(nodeName)))[:6]
	// Keep the first 8 chars of the node name so the Job is still recognisable.
	short := nodeName
	if len(short) > 8 {
		short = short[:8]
	}
	return fmt.Sprintf("preflight-%s-%s", short, h)
}

// BuildJobSpec creates a Kubernetes Job spec for a single node preflight validation.
//
// Security notes (NFR-2 compliance):
//   - The host root filesystem ("/") is NOT mounted. Only the specific paths
//     required by the preflight checks are exposed:
//     /usr/sbin, /sbin (nvme binary search), /lib64, /usr/lib64, /lib,
//     /usr/lib (dynamic loader/libraries), /etc/os-release (OS detection),
//     /sys (kernel module check), and /proc (kernel module check).
//   - PackageChecker invokes the host dynamic loader explicitly with the
//     mounted host library paths rather than using chroot, so CAP_SYS_CHROOT
//     is not required.
func (jm *JobManager) BuildJobSpec(nodeName string) *batchv1.Job {
	backoffLimit := int32(0)
	privileged := false
	readOnlyFS := true
	noEscalation := false
	runNonRoot := true
	runAsUID := preflightRunAsUser
	ttl := defaultTTLSeconds
	activeDeadline := defaultActiveDeadlineSeconds
	hostPathDir := corev1.HostPathDirectory
	hostPathFile := corev1.HostPathFile

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      preflightJobName(nodeName),
			Namespace: jm.namespace,
			Labels: map[string]string{
				"app":                           "csi-vxflexos-preflight",
				"csi-vxflexos.dellemc.com/role": "preflight",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttl,
			ActiveDeadlineSeconds:   &activeDeadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app":                           "csi-vxflexos-preflight",
						"csi-vxflexos.dellemc.com/role": "preflight",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					NodeName:           nodeName,
					ServiceAccountName: jm.serviceAccount,
					// Pod-level security context: non-root execution with
					// RuntimeDefault seccomp. These are standard Kubernetes
					// fields that work on both vanilla K8s and OpenShift.
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &runNonRoot,
						RunAsUser:    &runAsUID,
						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeRuntimeDefault,
						},
					},
					Containers: []corev1.Container{
						{
							Name:  "preflight",
							Image: jm.image,
							SecurityContext: &corev1.SecurityContext{
								Privileged:               &privileged,
								ReadOnlyRootFilesystem:   &readOnlyFS,
								AllowPrivilegeEscalation: &noEscalation,
								RunAsNonRoot:             &runNonRoot,
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{"ALL"},
								},
							},
							Env: []corev1.EnvVar{
								{Name: "X_CSI_MODE", Value: "preflight"},
								{Name: "X_CSI_POWERFLEX_KUBE_NODE_NAME", Value: nodeName},
								{Name: "X_CSI_DRIVER_NAMESPACE", Value: jm.namespace},
							},
							// Only mount the specific host paths required by the preflight checks.
							// FR-PREFLIGHT-2 / NFR-2: no host root mount — avoids exposing kubelet
							// credentials, pod service-account tokens, and secret volumes.
							VolumeMounts: []corev1.VolumeMount{
								{Name: "tmp-dir", MountPath: "/tmp"},
								{Name: "host-sbin", MountPath: "/noderoot/sbin", ReadOnly: true},
								{Name: "host-usr-sbin", MountPath: "/noderoot/usr/sbin", ReadOnly: true},
								{Name: "host-usr-local-sbin", MountPath: "/noderoot/usr/local/sbin", ReadOnly: true},
								{Name: "host-lib64", MountPath: "/noderoot/lib64", ReadOnly: true},
								{Name: "host-usr-lib64", MountPath: "/noderoot/usr/lib64", ReadOnly: true},
								{Name: "host-lib", MountPath: "/noderoot/lib", ReadOnly: true},
								{Name: "host-usr-lib", MountPath: "/noderoot/usr/lib", ReadOnly: true},
								{Name: "host-os-release", MountPath: "/noderoot/etc/os-release", ReadOnly: true},
								{Name: "host-sys", MountPath: "/noderoot/sys", ReadOnly: true},
								{Name: "host-proc", MountPath: "/noderoot/proc", ReadOnly: true},
							},
						},
					},
					Volumes: []corev1.Volume{
						{Name: "tmp-dir", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "host-sbin", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/sbin", Type: &hostPathDir}}},
						{Name: "host-usr-sbin", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/usr/sbin", Type: &hostPathDir}}},
						// HostPathDirectory matches the CSI PowerFlex driver node DaemonSet
						// (node.yaml in both Helm and Operator configs). The driver already
						// ships with type: Directory for these three paths and runs on all
						// supported distributions (RHEL, RHCOS/OpenShift, Ubuntu, SLES)
						// without startup failures — which proves these paths exist on every
						// CSM-supported OS. Using the same type keeps the preflight Job's
						// volume contract identical to the driver it validates.
						{Name: "host-usr-local-sbin", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/usr/local/sbin", Type: &hostPathDir}}},
						{Name: "host-lib64", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/lib64", Type: &hostPathDir}}},
						{Name: "host-usr-lib64", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/usr/lib64", Type: &hostPathDir}}},
						{Name: "host-lib", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/lib", Type: &hostPathDir}}},
						{Name: "host-usr-lib", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/usr/lib", Type: &hostPathDir}}},
						{Name: "host-os-release", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/etc/os-release", Type: &hostPathFile}}},
						{Name: "host-sys", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/sys", Type: &hostPathDir}}},
						{Name: "host-proc", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/proc", Type: &hostPathDir}}},
					},
				},
			},
		},
	}
}

// deleteOptions returns DeleteOptions with background propagation so child pods
// are garbage-collected immediately when the Job is deleted (avoids orphan pods).
func deleteOptions() metav1.DeleteOptions {
	prop := metav1.DeletePropagationBackground
	return metav1.DeleteOptions{PropagationPolicy: &prop}
}
