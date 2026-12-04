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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
)

// maxEventNameLen is the maximum length of a Kubernetes resource name (RFC 1123 / DNS label).
const maxEventNameLen = 253

// preflightEventName returns a Kubernetes-safe Event name for the given node and reason.
// Node names can be up to 253 characters; prefixing with the reason would overflow the limit.
// When the naive "<nodeName>.<reason>" form exceeds 253 characters, the node name is shortened
// to 100 characters and a 8-hex-character sha256 suffix is appended to prevent collisions.
func preflightEventName(nodeName, reason string) string {
	full := fmt.Sprintf("%s.%s", nodeName, reason)
	if len(full) <= maxEventNameLen {
		return full
	}
	short := nodeName
	if len(short) > 100 {
		short = short[:100]
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(nodeName+reason)))[:8]
	return fmt.Sprintf("%s.%s-%s", short, reason, hash)
}

// Migration event reason constants.
const (
	EventPreflightStarted     = "PreflightStarted"
	EventPreflightPassed      = "PreflightPassed"
	EventPreflightFailed      = "PreflightFailed"
	EventCutoverStarted       = "CutoverStarted"
	EventCutoverCompleted     = "CutoverCompleted"
	EventPostValidationPassed = "PostValidationPassed"
	EventPostValidationFailed = "PostValidationFailed"
	// EventDowntimeNotMeasurable is emitted on the PVC when NodePublish completes
	// but no CutoverStarted timestamp was recorded (node crash, forced detach, or
	// fresh scheduling without a prior SDC pod). The cutover itself succeeded —
	// only downtime measurement is unavailable.
	EventDowntimeNotMeasurable = "DowntimeNotMeasurable"
	// EventCutoverStartStampFailed is emitted on the PVC when the SDC unpublish
	// path completed successfully but the driver could not stamp
	// AnnotationCutoverStartTimestamp on the PV. The SDC IO path is already
	// severed; only the downtime metric will be absent on the destination node.
	// Using a distinct reason (instead of PostValidationFailed) prevents premature
	// post-validation alerts when the failure actually occurred at cutover-start.
	EventCutoverStartStampFailed = "CutoverStartStampFailed"
)

// MigrationEventEmitter emits Kubernetes Events for migration-phase transitions.
type MigrationEventEmitter struct {
	recorder  record.EventRecorder
	clientset kubernetes.Interface
}

// NewMigrationEventEmitter creates an emitter using the given EventRecorder.
// clientset is used for synchronous terminal-event delivery (see
// EmitTerminalPreflightEvent); pass nil to disable that path.
func NewMigrationEventEmitter(recorder record.EventRecorder, clientset kubernetes.Interface) *MigrationEventEmitter {
	return &MigrationEventEmitter{recorder: recorder, clientset: clientset}
}

// driverNamespace returns the namespace in which the CSI driver is deployed.
// It reads X_CSI_DRIVER_NAMESPACE from the environment (set by the Helm chart
// or the CSM Operator) and falls back to "default" only when the variable is
// absent. Used for namespaced-object events (PVC, Pod).
func driverNamespace() string {
	if ns := os.Getenv("X_CSI_DRIVER_NAMESPACE"); ns != "" {
		return ns
	}
	return "default"
}

// nodeEventNamespace returns the namespace that must be used for Kubernetes
// Events whose involvedObject is a Node (a cluster-scoped resource).
//
// Kubernetes enforces that event.namespace == involvedObject.namespace.
// Nodes are cluster-scoped, so their involvedObject.namespace is always "".
// The Events API requires event.namespace to be non-empty, so the conventional
// namespace for Node events is "default" — the same namespace used by core
// Kubernetes node controllers (node-lifecycle, cloud-node-manager, etc.).
//
// Using driverNamespace() (e.g. "vxflexos") for Node events produces:
//
//	involvedObject.namespace: Invalid value: "": does not match event.namespace
//
// because Kubernetes validates that the Event's namespace and the
// involvedObject's namespace agree (both must be "" for cluster-scoped objects,
// but the Events API stores them under a namespace so "default" is the standard
// proxy).
func nodeEventNamespace() string {
	return "default"
}

// EmitPreflightEvent creates a preflight Node Event (PreflightStarted,
// PreflightPassed, or PreflightFailed) directly via the Kubernetes API,
// bypassing the asynchronous EventBroadcaster entirely.
//
// All three preflight events use this path so delivery is consistent and
// observable for every phase of the one-shot worker.
//
// On the first run Create is used. On re-runs the Event already exists under
// the same deterministic name; in that case the method patches lastTimestamp
// and message using only patch permission — no get is required, which matches
// the RBAC granted to the vxflexos-preflight ServiceAccount (create + patch).
func (e *MigrationEventEmitter) EmitPreflightEvent(ctx context.Context, nodeName, reason, eventType, message string) error {
	if e.clientset == nil {
		return fmt.Errorf("clientset is nil — cannot emit preflight event synchronously")
	}
	// Node events must always live in "default" — see nodeEventNamespace().
	ns := nodeEventNamespace()
	now := metav1.Now()
	evName := preflightEventName(nodeName, reason)
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      evName,
			Namespace: ns,
		},
		InvolvedObject: corev1.ObjectReference{
			Kind:       "Node",
			Name:       nodeName,
			APIVersion: "v1",
		},
		Reason:         reason,
		Message:        message,
		Type:           eventType,
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
		Source: corev1.EventSource{
			Component: "csi-powerflex-preflight",
		},
	}

	_, err := e.clientset.CoreV1().Events(ns).Create(ctx, ev, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}

	// Event already exists from a previous run. Patch lastTimestamp, message,
	// and increment count to visibly refresh it. Only patch permission is needed.
	//
	// count is intentionally set to 2 (not incremented) because reading the
	// current count would require Events "get" RBAC, which is not granted to
	// the preflight ServiceAccount (create + patch only). The important signal
	// for operators is lastTimestamp changing, not an exact repeat count.
	patch := map[string]interface{}{
		"lastTimestamp": now.UTC().Format("2006-01-02T15:04:05Z"),
		"message":       message,
		"count":         2,
	}
	patchBytes, marshalErr := json.Marshal(patch)
	if marshalErr != nil {
		return fmt.Errorf("failed to marshal patch for event %q: %w", evName, marshalErr)
	}
	_, patchErr := e.clientset.CoreV1().Events(ns).Patch(
		ctx, evName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	return patchErr
}

// EmitCutoverStarted emits a Normal event on a PVC when cutover begins.
func (e *MigrationEventEmitter) EmitCutoverStarted(pvc runtime.Object) {
	e.recorder.Event(pvc, corev1.EventTypeNormal, EventCutoverStarted,
		"Storage transport cutover started")
}

// EmitCutoverCompleted emits a Normal event on a PVC when cutover finishes.
func (e *MigrationEventEmitter) EmitCutoverCompleted(pvc runtime.Object) {
	e.recorder.Event(pvc, corev1.EventTypeNormal, EventCutoverCompleted,
		"Storage transport cutover completed successfully")
}

// EmitPostValidationPassed emits a Normal event on a Pod after post-cutover validation passes.
func (e *MigrationEventEmitter) EmitPostValidationPassed(pod runtime.Object) {
	e.recorder.Event(pod, corev1.EventTypeNormal, EventPostValidationPassed,
		"Post-cutover validation passed")
}

// EmitPostValidationFailed emits a Warning event on a Pod after post-cutover validation fails.
func (e *MigrationEventEmitter) EmitPostValidationFailed(pod runtime.Object, message string) {
	e.recorder.Event(pod, corev1.EventTypeWarning, EventPostValidationFailed, message)
}

// EmitDowntimeNotMeasurable emits a Warning event on the PVC when cutover
// completed but no CutoverStarted timestamp was available (node crash, forced
// detach, stale annotation, or fresh scheduling without a prior SDC pod).
// The cutover itself succeeded — only the downtime metric is unavailable.
func (e *MigrationEventEmitter) EmitDowntimeNotMeasurable(pvc runtime.Object, message string) {
	e.recorder.Event(pvc, corev1.EventTypeWarning, EventDowntimeNotMeasurable, message)
}

// EmitCutoverStartStampFailed emits a Warning event on the PVC when the SDC
// unpublish completed but the driver could not stamp the cutover-start
// timestamp on the PV. This is distinct from PostValidationFailed which is
// reserved for failures on the destination NVMe node after mount succeeds.
func (e *MigrationEventEmitter) EmitCutoverStartStampFailed(pvc runtime.Object, message string) {
	e.recorder.Event(pvc, corev1.EventTypeWarning, EventCutoverStartStampFailed, message)
}
