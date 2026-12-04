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
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
)

// nvmeTCPTopologyKeySuffix is the suffix the CSI driver appends to a
// system ID when NVMe/TCP transport is active on that node.
const nvmeTCPTopologyKeySuffix = "-nvmetcp"

// errAlreadyStamped is returned by stampCutoverStart when
// AnnotationCutoverStartTimestamp is already present on the PV AND its age is
// within staleCutoverThreshold, indicating a kubelet retry of NodeUnpublishVolume.
// OnNodeUnpublish treats this sentinel as a no-op: the first T1 is authoritative
// and no duplicate event is emitted.
//
// If the existing T1 is older than staleCutoverThreshold, stampCutoverStart
// overwrites it with a fresh timestamp so the new cutover cycle can be measured
// accurately (interrupted migration / rollback + retry scenario — ER FR-4.3).
var errAlreadyStamped = fmt.Errorf("cutover-start timestamp already present")

const (
	// AnnotationOriginalAffinityKey is set by the operator on a PV as an annotation
	// BEFORE patching its nodeAffinity from an SDC topology key to an NVMe/TCP key.
	//
	// Value: the original SDC topology key, e.g.
	//   "csi-vxflexos.dellemc.com/df0098ecbb8a250f"
	//
	// Annotation (not label) is required because the value contains a '/' which is
	// valid in annotation values but forbidden in Kubernetes label values.
	//
	// Purposes:
	//   1. Migration detection — IsMigrationVolume (Gate 2) reads this annotation to
	//      distinguish a migrated PV from one freshly provisioned on NVMe/TCP.
	//   2. Rollback — the operator reads this annotation to restore the original SDC
	//      affinity key, then removes the annotation.
	AnnotationOriginalAffinityKey = AnnotationPrefix + "migration-original-affinity-key"

	// AnnotationCutoverStartTimestamp is stamped on a PV by the SDC node pod
	// during NodeUnpublishVolume when it detects a migration volume. It records
	// the RFC3339Nano timestamp at which the SDC IO path was severed — the true
	// start of the cutover downtime window (BR NFR-1 / Q13).
	//
	// The NVMe node pod reads this annotation during NodePublishVolume to compute
	// real end-to-end workload downtime (T2 - T1) and emit it as
	// csm_migration_workload_downtime_seconds. The annotation is removed after
	// the metric is recorded.
	AnnotationCutoverStartTimestamp = AnnotationPrefix + "migration-cutover-start-timestamp"

	// AnnotationMigrationCompleted is stamped on a PV after a successful migration
	// cutover (OnNodePublishComplete). Its presence tells IsMigrationVolume that
	// this PV has already completed migration and should not re-enter the cutover
	// path on subsequent NodePublish calls — preventing repeated
	// DowntimeNotMeasurable events. The operator removes this annotation if
	// rollback is needed, re-opening the migration path.
	AnnotationMigrationCompleted = AnnotationPrefix + "migration-completed"
)

// staleCutoverThreshold is the maximum age of AnnotationCutoverStartTimestamp
// before it is considered stale (node crash / forced detach scenario). Stale
// timestamps are ignored and no downtime metric is recorded.
const staleCutoverThreshold = 1 * time.Hour

// migrationWindowCacheTTL is how long the cached migrationWindowOpen value is
// considered fresh. After this duration, the next IsMigrationVolume call
// triggers a background Node LIST to refresh it. This balances API cost
// (one LIST per TTL per node pod) against label-change responsiveness.
const migrationWindowCacheTTL = 30 * time.Second

// MigrationHook detects migration scenarios during NodeUnpublish/NodePublish
// and emits cutover events + records real workload downtime metrics (FR-6.1/FR-6.2).
//
// Cutover timing model (BR NFR-1 / Q13):
//
//	NodeUnpublish on SDC node  → CutoverStarted event + stamp T1 on PV annotation
//	NodePublish  on NVMe node  → CutoverCompleted event + measure T2-T1 = real downtime
//
// If NodeUnpublish never fires (node crash, forced detach), T1 annotation is absent.
// In that case NodePublish emits CutoverCompleted with a Warning event noting that
// no T1 was recorded — no metric observation is made (avoids garbage data).
type MigrationHook struct {
	clientset kubernetes.Interface
	emitter   *MigrationEventEmitter
	metrics   *MigrationMetrics
	nodeName  string

	// migrationWindowOpen caches whether any node in the cluster carries
	// migration-preflight=true. It is refreshed lazily when the TTL expires
	// (migrationWindowCacheTTL). This avoids a cluster-wide Node LIST on
	// every NodePublish/NodeUnpublish call while ensuring label changes are
	// picked up within the TTL window. Thread-safe via atomic operations.
	migrationWindowOpen      atomic.Bool
	migrationWindowLastCheck atomic.Int64 // Unix nanoseconds of last refresh
}

// NewMigrationHook creates a hook wired to the given event recorder and metrics.
// It performs a one-time Node LIST to cache whether the migration window is open
// (migration-preflight=true label present on any node). Call RefreshMigrationWindow
// to update the cache when the label is added or removed.
func NewMigrationHook(cs kubernetes.Interface, recorder record.EventRecorder, reg prometheus.Registerer, nodeName string) *MigrationHook {
	h := &MigrationHook{
		clientset: cs,
		emitter:   NewMigrationEventEmitter(recorder, nil),
		metrics:   NewMigrationMetrics(reg, nodeName),
		nodeName:  nodeName,
	}
	h.refreshMigrationWindowInternal(context.Background())
	return h
}

// RegisterMetricsWithRegistry re-registers the hook's downtime metric with the
// provided Prometheus registerer. Called by the driver's startCollectors when
// the shared metrics server is enabled after the hook was already initialized
// independently (via initMigrationHook). This wires the existing metric to the
// shared /metrics endpoint without replacing the event recorder or PV annotation
// logic that was already in use.
//
// Safe to call on a nil receiver — degrades gracefully.
func (h *MigrationHook) RegisterMetricsWithRegistry(reg prometheus.Registerer) {
	if h == nil || reg == nil {
		return
	}
	h.metrics = NewMigrationMetrics(reg, h.nodeName)
}

// RefreshMigrationWindow re-checks whether the migration window is open.
// Call this when operator activity (labeling/unlabeling nodes) may have changed
// the cluster state. The check is a single LIST with a label selector — O(1) cost.
func (h *MigrationHook) RefreshMigrationWindow(ctx context.Context) {
	if h == nil {
		return
	}
	h.refreshMigrationWindowInternal(ctx)
}

// migrationWindowErrorTTL is the back-off interval used after a failed Node
// LIST. It is shorter than migrationWindowCacheTTL to pick up label changes
// quickly when connectivity is restored, while preventing a tight retry loop
// that would hammer the API server.
const migrationWindowErrorTTL = 5 * time.Second

func (h *MigrationHook) refreshMigrationWindowInternal(ctx context.Context) {
	nodes, err := h.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: MigrationLabel + "=true",
		Limit:         1,
	})
	if err != nil {
		// Update the timestamp with the error back-off TTL so subsequent calls
		// within that window don't retry immediately (avoids hammering the API
		// when it is temporarily unavailable). The cached open/closed value is
		// preserved to degrade gracefully.
		h.migrationWindowLastCheck.Store(time.Now().Add(migrationWindowErrorTTL - migrationWindowCacheTTL).UnixNano())
		return
	}
	h.migrationWindowOpen.Store(len(nodes.Items) > 0)
	h.migrationWindowLastCheck.Store(time.Now().UnixNano())
}

// isMigrationWindowOpen returns the cached migration window state, refreshing
// it if the TTL has elapsed. This avoids a cluster-wide Node LIST on every call
// while ensuring the cache stays reasonably current (within migrationWindowCacheTTL).
// Thread-safe: uses atomic operations for concurrent access from
// NodePublish/NodeUnpublish goroutines.
func (h *MigrationHook) isMigrationWindowOpen(ctx context.Context) bool {
	lastCheck := time.Unix(0, h.migrationWindowLastCheck.Load())
	if time.Since(lastCheck) < migrationWindowCacheTTL {
		return h.migrationWindowOpen.Load()
	}
	h.refreshMigrationWindowInternal(ctx)
	return h.migrationWindowOpen.Load()
}

// IsMigrationVolume reports whether a PV represents an active SDC-to-NVMe/TCP
// migration cutover. Three conditions must all be true:
//
//  1. The PV's nodeAffinity contains at least one MatchExpression whose key
//     ends with "-nvmetcp".
//
//  2. The PV carries AnnotationOriginalAffinityKey — set by the operator in
//     the migration runbook BEFORE patching the affinity key to NVMe.
//     Annotation (not label) is used because the SDC topology key value
//     contains '/' which is forbidden in Kubernetes label values. A freshly
//     provisioned NVMe/TCP PV never carries this annotation, so Gate 2
//     reliably distinguishes migrated PVs with no driver auto-detection.
//
//  3. At least one node in the cluster carries migration-preflight=true.
//     The label is placed on the NVMe destination node to open the migration
//     window. NodeUnpublish runs on the SDC source node which never carries
//     this label — checking only the current node would cause CutoverStarted
//     to never fire. A cluster-wide List with a label selector is cheap
//     (returns at most the small set of nodes being migrated to).
func (h *MigrationHook) IsMigrationVolume(ctx context.Context, pvName string) (bool, error) {
	pv, err := h.clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to get PV %s: %w", pvName, err)
	}
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return false, nil
	}

	// Gate 1: NVMe/TCP topology key present.
	nvmeTCPKey := false
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if strings.HasSuffix(expr.Key, nvmeTCPTopologyKeySuffix) {
				nvmeTCPKey = true
				break
			}
		}
		if nvmeTCPKey {
			break
		}
	}
	if !nvmeTCPKey {
		return false, nil
	}

	// Gate 2a: migration-completed annotation absent — a completed migration is no
	// longer an active cutover. The operator removes this annotation if rollback
	// is needed, re-opening the migration path.
	if pv.Annotations[AnnotationMigrationCompleted] != "" {
		return false, nil
	}

	// Gate 2b: operator-set annotation must be present. The operator annotates the
	// PV with AnnotationOriginalAffinityKey (= original SDC key) before patching
	// the affinity. A freshly provisioned NVMe/TCP PV never has this annotation,
	// so Gate 2b reliably distinguishes migrated PVs without auto-detection.
	// Annotation (not label) is required because the value contains '/' which is
	// forbidden in Kubernetes label values.
	if pv.Annotations[AnnotationOriginalAffinityKey] == "" {
		return false, nil
	}

	// Gate 3: at least one node carries migration-preflight=true.
	// Uses a TTL-cached value refreshed lazily to avoid a per-volume Node LIST
	// while ensuring label changes are picked up within migrationWindowCacheTTL.
	return h.isMigrationWindowOpen(ctx), nil
}

// OnNodeUnpublish is called from NodeUnpublishVolume on the SDC node after the
// SDC unmount succeeds for a migration volume. It:
//  1. Emits CutoverStarted on the PVC — the IO path to SDC is now severed.
//  2. Stamps AnnotationCutoverStartTimestamp (RFC3339Nano) on the PV so the
//     NVMe node pod can read T1 and compute the real end-to-end downtime.
//
// Safe to call with nil hook or empty pvName — degrades gracefully.
func (h *MigrationHook) OnNodeUnpublish(ctx context.Context, pvName string, pvcObj runtime.Object) {
	if h == nil || pvName == "" {
		return
	}
	if err := h.stampCutoverStart(ctx, pvName); err != nil {
		if err == errAlreadyStamped {
			// Kubelet retry of NodeUnpublishVolume — T1 already recorded.
			// Do not re-emit CutoverStarted or overwrite the original timestamp.
			return
		}
		// Non-fatal stamp failure: emit CutoverStarted so the operator knows
		// the IO path was severed, then emit CutoverStartStampFailed so they
		// know the downtime metric will not be recorded. Use
		// CutoverStartStampFailed (not PostValidationFailed) to avoid
		// triggering post-validation alerts prematurely.
		h.emitter.EmitCutoverStarted(pvcObj)
		h.emitMigrationLog(pvName, TransportSDC, "cutover-start", "started")
		h.emitter.EmitCutoverStartStampFailed(pvcObj,
			fmt.Sprintf("failed to stamp cutover-start timestamp on PV %s: %v — downtime metric will not be recorded", pvName, err))
		return
	}
	// Stamp succeeded — emit event and structured log.
	h.emitter.EmitCutoverStarted(pvcObj)
	// FR-6.3: structured JSON log for the cutover-start event.
	h.emitMigrationLog(pvName, TransportSDC, "cutover-start", "started")
}

// stampCutoverStart writes AnnotationCutoverStartTimestamp on the PV using a
// JSON merge patch instead of a full object Update. Merge patches modify only
// the targeted annotation key and do not conflict with concurrent writes by
// other controllers (pv-controller, volume-attachment) that touch unrelated
// fields — eliminating the optimistic-concurrency failures that a full Update
// encounters during active node drains.
//
// Idempotency rules:
//   - No existing T1: stamp now. Normal first-call path.
//   - Existing T1, age <= staleCutoverThreshold: return errAlreadyStamped.
//     The existing timestamp is a fresh kubelet retry; the first T1 is
//     authoritative and OnNodeUnpublish skips duplicate event emission.
//   - Existing T1, age > staleCutoverThreshold OR unparseable: overwrite with
//     a fresh timestamp. This covers ER FR-4.3 (interrupted migration / resume)
//     and rollback-then-retry: the operator removed migration-completed to
//     re-open the migration path, the old stale T1 must not block the new cycle.
func (h *MigrationHook) stampCutoverStart(ctx context.Context, pvName string) error {
	pv, err := h.clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get PV %s before stamping cutover-start: %w", pvName, err)
	}
	if existing := pv.Annotations[AnnotationCutoverStartTimestamp]; existing != "" {
		// Parse the existing timestamp to decide: kubelet retry (fresh → no-op)
		// or stale (interrupted/rolled-back migration → overwrite for new cycle).
		if t1, parseErr := time.Parse(time.RFC3339Nano, existing); parseErr == nil {
			if time.Since(t1) <= staleCutoverThreshold {
				// Fresh timestamp — this is a kubelet retry, not a new cutover.
				return errAlreadyStamped
			}
			// Stale timestamp — fall through to overwrite it with a fresh T1
			// so the resumed migration can be measured accurately.
		}
		// Unparseable timestamp — also overwrite; a corrupt T1 is unusable.
	}
	t1 := time.Now().UTC().Format(time.RFC3339Nano)
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{
				AnnotationCutoverStartTimestamp: t1,
			},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal cutover-start patch: %w", err)
	}
	// JSON merge-patches carry no resourceVersion, so the API server never
	// returns HTTP 409 Conflict for them — a conflict-retry loop is both
	// unreachable and misleading. A single Patch call is correct here.
	_, err = h.clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch PV cutover-start annotation: %w", err)
	}
	return nil
}

// OnNodePublishComplete is called after NodePublishVolume succeeds on the NVMe
// node for a migration volume. It:
//  1. Reads T1 from AnnotationCutoverStartTimestamp on the PV.
//  2. If T1 is present and fresh: computes real downtime T2-T1, records
//     csm_migration_workload_downtime_seconds histogram, removes the annotation.
//  3. If T1 is absent or stale (node crash / forced detach path): emits a
//     Warning event noting no prior CutoverStarted was recorded — no metric.
//  4. Always emits CutoverCompleted on the PVC and PostValidationPassed on the Pod.
func (h *MigrationHook) OnNodePublishComplete(ctx context.Context, pvName string, pvcObj runtime.Object, podObj runtime.Object, systemID string) {
	t2 := time.Now().UTC()

	h.emitter.EmitCutoverCompleted(pvcObj)
	h.emitter.EmitPostValidationPassed(podObj)

	// Read T1 from PV annotation.
	pv, err := h.clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		// Can't read PV — cutover mount itself succeeded so PostValidationPassed
		// was already emitted above. Emit DowntimeNotMeasurable (not PostValidationFailed,
		// which would signal a mount failure) so the operator knows why no downtime
		// metric was recorded.
		h.emitter.EmitDowntimeNotMeasurable(pvcObj,
			fmt.Sprintf("CutoverCompleted but could not read PV %s for downtime measurement: %v", pvName, err))
		h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-complete", "pv-read-error")
		return
	}

	t1Str := pv.Annotations[AnnotationCutoverStartTimestamp]
	if t1Str == "" {
		// No T1 — NodeUnpublish never fired (fresh scheduling without a prior
		// SDC pod, node crash, or forced detach). Cutover itself succeeded;
		// only downtime measurement is unavailable.
		h.emitter.EmitDowntimeNotMeasurable(pvcObj,
			fmt.Sprintf("CutoverCompleted on PV %s without prior CutoverStarted — "+
				"possible node crash or forced detach; workload downtime not measurable", pvName))
		h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-complete", "downtime-not-measurable")
		h.stampMigrationCompleted(ctx, pvName)
		return
	}

	t1, err := time.Parse(time.RFC3339Nano, t1Str)
	if err != nil {
		h.emitter.EmitDowntimeNotMeasurable(pvcObj,
			fmt.Sprintf("CutoverCompleted on PV %s: invalid cutover-start timestamp %q: %v", pvName, t1Str, err))
		h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-complete", "invalid-timestamp")
		h.removeCutoverStartAnnotation(ctx, pvName)
		h.stampMigrationCompleted(ctx, pvName)
		return
	}

	if t2.Sub(t1) > staleCutoverThreshold {
		// Stale — gap too large to be a real planned migration (e.g. node was down for hours).
		// Both the stale T1 annotation and the migration-completed annotation are written here.
		//
		// Rollback / retry interaction: if the operator later removes migration-completed to
		// re-open the migration path after a crash recovery, removeCutoverStartAnnotation has
		// already removed the stale T1. The PV therefore has no cutover-start annotation and
		// no migration-completed annotation — a fresh cordon/drain cycle starts cleanly and
		// OnNodeUnpublish will stamp a new T1 for accurate downtime measurement.
		h.emitter.EmitDowntimeNotMeasurable(pvcObj,
			fmt.Sprintf("CutoverCompleted on PV %s: cutover-start timestamp is stale (%s ago > %s threshold); "+
				"workload downtime not recorded", pvName, t2.Sub(t1).Round(time.Second), staleCutoverThreshold))
		h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-complete", "stale-timestamp")
		h.removeCutoverStartAnnotation(ctx, pvName)
		h.stampMigrationCompleted(ctx, pvName)
		return
	}

	// Happy path: record real end-to-end workload downtime.
	downtime := t2.Sub(t1).Seconds()
	h.metrics.ObserveDowntime(h.nodeName, systemID, downtime)
	h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-complete", fmt.Sprintf("pass:downtime=%.3fs", downtime))
	h.removeCutoverStartAnnotation(ctx, pvName)
	h.stampMigrationCompleted(ctx, pvName)
}

// removeCutoverStartAnnotation removes AnnotationCutoverStartTimestamp from the
// PV after the metric is recorded (or discarded). Uses a JSON merge patch with
// a null value to delete just the target annotation key — avoids a full object
// Get+Update which conflicts with concurrent controller writes during node drain.
// Best-effort — errors are ignored since the annotation is cosmetic at this point.
func (h *MigrationHook) removeCutoverStartAnnotation(ctx context.Context, pvName string) {
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				AnnotationCutoverStartTimestamp: nil,
			},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return
	}
	_, _ = h.clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
}

// stampMigrationCompleted writes AnnotationMigrationCompleted on the PV so that
// subsequent NodePublish calls do not re-enter the migration cutover path.
// Uses a JSON merge patch so only the target annotation key is modified.
// Best-effort — errors are ignored since the worst outcome is a redundant
// DowntimeNotMeasurable event on the next NodePublish.
func (h *MigrationHook) stampMigrationCompleted(ctx context.Context, pvName string) {
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{
				AnnotationMigrationCompleted: time.Now().UTC().Format(time.RFC3339Nano),
			},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return
	}
	_, _ = h.clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
}

// OnNodePublishFailed is called when NodePublishVolume fails for a migration volume.
// It emits PostValidationFailed on the Pod and a structured migration log entry
// so that publish-failure events are visible in the observability pipeline alongside
// cutover-start and cutover-complete entries (FR-6.3).
//
// reason comes from buildNGUID, WWNToDevicePathX, or publishNVMEVolume error strings
// which may contain IPs, NQNs, or credentials. FR-6.3 requires sensitive data to be
// excluded at the emission layer, so reason is sanitized before writing to the log.
// The unsanitized reason is preserved for the K8s Event (operator-visible, not in logs).
func (h *MigrationHook) OnNodePublishFailed(pvName string, podObj runtime.Object, reason string) {
	h.emitter.EmitPostValidationFailed(podObj, reason)
	h.emitMigrationLog(pvName, TransportNVMeTCP, "cutover-publish-failed", SanitizeLogMessage(reason))
}

// NodePublishMigrationCheck returns true when the PV is a migration volume.
// Safe to call with nil hook or empty pvName.
func (h *MigrationHook) NodePublishMigrationCheck(ctx context.Context, pvName string) (bool, error) {
	if h == nil || pvName == "" {
		return false, nil
	}
	return h.IsMigrationVolume(ctx, pvName)
}

// NodeUnpublishMigrationCheck returns true when the PV is a migration volume
// whose SDC IO path is being severed. Uses the same three gates as
// IsMigrationVolume but is called from the SDC node pod (s.useNVME = false).
// Safe to call with nil hook or empty pvName.
func (h *MigrationHook) NodeUnpublishMigrationCheck(ctx context.Context, pvName string) (bool, error) {
	if h == nil || pvName == "" {
		return false, nil
	}
	return h.IsMigrationVolume(ctx, pvName)
}

// emitMigrationLog emits one structured JSON migration log entry to stderr.
// FR-6.3: all migration-phase operations must produce a structured JSON log
// entry so that observability pipelines can parse them without regex.
// See MigrationLogEntry for why stderr is used instead of csmlog.
func (h *MigrationHook) emitMigrationLog(pvName, transport, checkName, checkResult string) {
	entry := NewMigrationLogEntry("cutover", h.nodeName, pvName, transport, checkName, checkResult)
	if b, err := json.Marshal(entry); err == nil {
		fmt.Fprintln(os.Stderr, string(b))
	}
}

// PVCRefFromPV resolves the PVC namespace, name, and UID from pv.Spec.ClaimRef.
func (h *MigrationHook) PVCRefFromPV(ctx context.Context, pvName string) (namespace, name string, uid types.UID) {
	if h == nil || pvName == "" {
		return "", "", ""
	}
	pv, err := h.clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil || pv.Spec.ClaimRef == nil {
		return "", "", ""
	}
	return pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name, pv.Spec.ClaimRef.UID
}

// CreatePVCReference creates a minimal PVC object reference for event emission.
// TypeMeta (Kind, APIVersion) is populated so the EventRecorder can build a
// correctly typed InvolvedObject. UID is included so "kubectl describe pvc"
// filters events by involvedObject.uid — without it the event is not shown.
func CreatePVCReference(namespace, name string, uid types.UID) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PersistentVolumeClaim",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       uid,
		},
	}
}

// CreatePodReference creates a minimal Pod object reference for event emission.
// TypeMeta (Kind, APIVersion) is populated so the EventRecorder can build a
// correctly typed InvolvedObject. UID is included so "kubectl describe pod"
// filters events by involvedObject.uid — without it the event is not shown.
func CreatePodReference(namespace, name string, uid types.UID) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       uid,
		},
	}
}
