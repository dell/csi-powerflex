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

// nvme_cli_path.go reports the gonvme nvme-cli binary resolution at node startup and
// emits a single NVMeCLIBinaryNotFound Warning event when no binary is usable.
// The message templates and event fields are identical across
// the PowerFlex, PowerStore, and PowerMax drivers; only the event source differs.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dell/csi-powerflex/v2/k8sutils"
	csmlog "github.com/dell/csmlog"
	csictx "github.com/dell/gocsi/context"
	"github.com/dell/gonvme"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	typedv1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

const (
	// nvmeCLIEventReason is the reason of the event emitted when no nvme-cli binary is usable
	nvmeCLIEventReason = "NVMeCLIBinaryNotFound"
	// nvmeCLIEventSource is the event source component for this driver's node plugin
	nvmeCLIEventSource = "csi-powerflex.node"
	// nvmeCLIGuidance tells the administrator how to configure the binary path
	nvmeCLIGuidance = "configure nvmeCliPath (Helm value) or X_CSI_NVME_CLI_PATH in the CSM Operator node environment list."
	// nvmeCLISourceConfigured is the gonvme resolution source for a configured path
	nvmeCLISourceConfigured = "configured"
)

var errNVMeCLINoClient = errors.New("kubernetes client unavailable")

// nvmeCLIEventClientset returns the clientset used to post the NVMeCLIBinaryNotFound event.
var nvmeCLIEventClientset = func() kubernetes.Interface { return k8sutils.Clientset }

// getNVMeCLIPath returns the trimmed X_CSI_NVME_CLI_PATH value; empty means not configured.
func getNVMeCLIPath(ctx context.Context) string {
	v, _ := csictx.LookupEnv(ctx, EnvNVMeCLIPath)
	return strings.TrimSpace(v)
}

// nvmeCLINotFoundMessage builds the canonical no-binary message shared by the log and the event.
func nvmeCLINotFoundMessage(res gonvme.NVMeCLIResolution) string {
	if res.HardRejected {
		return fmt.Sprintf("nvme-cli binary not found. Configured path rejected: %v; no default paths were tried; %s", res.Err, nvmeCLIGuidance)
	}
	return fmt.Sprintf("nvme-cli binary not found. Paths checked: %s; %s", strings.Join(res.PathsChecked, ", "), nvmeCLIGuidance)
}

// reportNVMeCLIResolution logs the nvme-cli resolution outcome in node mode and, when no binary
// is usable, emits the NVMeCLIBinaryNotFound event once per service instance. It never fails:
// NVMe operations report gonvme's unavailable error and other protocols are unaffected.
func (s *service) reportNVMeCLIResolution(ctx context.Context) {
	lib, ok := s.nvmeLib.(*gonvme.NVMe)
	if !ok || !s.isNodeMode() {
		return
	}
	res := lib.NVMeCLIResolution()
	log := csmlog.WithContext(ctx).WithFields(csmlog.Fields{
		"configured_path": res.ConfiguredPath,
		"resolved_path":   res.ResolvedPath,
		"source":          res.Source,
		"paths_checked":   res.PathsChecked,
	})

	switch {
	case res.Err != nil:
		msg := nvmeCLINotFoundMessage(res)
		log.WithFields(csmlog.Fields{"hard_rejected": res.HardRejected, "error": res.Err.Error()}).Error(msg)
		s.nvmeCLIEventMu.Lock()
		defer s.nvmeCLIEventMu.Unlock()
		if s.nvmeCLIEventEmitted {
			return
		}
		if err := s.emitNVMeCLIEvent(msg); err != nil {
			csmlog.WithContext(ctx).Warnf("Failed to emit %s event: %v", nvmeCLIEventReason, err)
			return
		}
		s.nvmeCLIEventEmitted = true
	case res.ConfiguredPath != "" && res.Source != nvmeCLISourceConfigured:
		log.Errorf("Configured NVMe-CLI path %s is not usable; using default path %s", res.ConfiguredPath, res.ResolvedPath)
	default:
		log.Info("NVMe-CLI binary resolved")
	}
}

// nvmeCLIEventSink wraps the node event sink so a failed event create is reported as the
// non-fatal WARNING instead of only being retried silently by the broadcaster.
type nvmeCLIEventSink struct {
	record.EventSink
}

// Create posts the event and reports a create failure without interrupting the broadcaster.
func (s nvmeCLIEventSink) Create(event *corev1.Event) (*corev1.Event, error) {
	created, err := s.EventSink.Create(event)
	if err != nil {
		csmlog.Warnf("Failed to emit %s event: %v", nvmeCLIEventReason, err)
	}
	return created, err
}

// newNVMeCLIEventBroadcaster creates the broadcaster backing the recorder; tests replace it.
var newNVMeCLIEventBroadcaster = func() record.EventBroadcaster { return record.NewBroadcaster() }

// newNVMeCLIEventRecorder builds the event recorder for the NVMeCLIBinaryNotFound event using
// the node service's existing recorder pattern (newFsCheckEventRecorder in mount.go). The source
// component is this feature's own, so the FS check recorder cannot be reused directly.
func newNVMeCLIEventRecorder(node string) (record.EventRecorder, error) {
	cs := nvmeCLIEventClientset()
	if cs == nil {
		return nil, errNVMeCLINoClient
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("failed to add scheme for %s events: %w", nvmeCLIEventReason, err)
	}
	broadcaster := newNVMeCLIEventBroadcaster()
	broadcaster.StartRecordingToSink(nvmeCLIEventSink{&typedv1core.EventSinkImpl{Interface: cs.CoreV1().Events("")}})
	return broadcaster.NewRecorder(scheme, corev1.EventSource{Component: nvmeCLIEventSource, Host: node}), nil
}

// emitNVMeCLIEvent records the Warning event against this node's Node object in the driver
// namespace. The caller holds nvmeCLIEventMu, so the lazy recorder init needs no extra lock.
func (s *service) emitNVMeCLIEvent(msg string) error {
	node := s.opts.KubeNodeName
	if s.nvmeCLIEventRecorder == nil {
		recorder, err := newNVMeCLIEventRecorder(node)
		if err != nil {
			return err
		}
		s.nvmeCLIEventRecorder = recorder
	}
	ref := &corev1.ObjectReference{APIVersion: "v1", Kind: "Node", Name: node, Namespace: DriverNamespace}
	s.nvmeCLIEventRecorder.Event(ref, corev1.EventTypeWarning, nvmeCLIEventReason, msg)
	return nil
}
