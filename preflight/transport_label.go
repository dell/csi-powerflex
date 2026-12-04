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
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// TransportLabel is the node label that overrides transport selection in auto mode.
	TransportLabel = "csi-vxflexos.dellemc.com/transport"
	// TransportNVMeTCP indicates NVMe/TCP transport.
	TransportNVMeTCP = "nvmetcp"
	// TransportSDC indicates SDC transport (default).
	TransportSDC = "sdc"
)

// TransportSelector determines the transport protocol for a node based on labels and prerequisites.
type TransportSelector struct {
	clientset kubernetes.Interface
}

// NewTransportSelector creates a new selector.
func NewTransportSelector(cs kubernetes.Interface) *TransportSelector {
	return &TransportSelector{clientset: cs}
}

// SelectTransportEx determines transport for auto mode considering both SDC and NVMe availability.
func (ts *TransportSelector) SelectTransportEx(ctx context.Context, nodeName, mode string, sdcAvailable, nvmeAvailable bool) (string, error) {
	if mode != "auto" {
		return mode, nil
	}

	node, err := ts.clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get node %s: %w", nodeName, err)
	}

	labelVal := node.Labels[TransportLabel]

	if labelVal == TransportNVMeTCP {
		if !nvmeAvailable {
			return "", fmt.Errorf("FailedPrecondition: node %s has transport label %q=%q but NVMe/TCP prerequisites are not met",
				nodeName, TransportLabel, TransportNVMeTCP)
		}
		return TransportNVMeTCP, nil
	}

	// No label — apply default SDC-first logic
	if sdcAvailable {
		return TransportSDC, nil
	}
	if nvmeAvailable {
		return TransportNVMeTCP, nil
	}
	// Neither transport is available — return empty to let the caller fall through
	// to the existing default behavior (e.g. NFS or error handling).
	return "", nil
}
