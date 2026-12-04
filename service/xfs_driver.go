// Copyright (c) Dell Inc. All Rights Reserved.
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
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dell/csi-metadata-retriever/retriever"
	"github.com/dell/csmlog"
	"github.com/dell/gofsutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
)

const (
	// KeyXFSFormatVersion is the StorageClass and VolumeContext key for an
	// explicit XFS on-disk format request.
	KeyXFSFormatVersion = "xfsFormatVersion"
)

// validateXFSFormatVersionParameter validates the driver-facing parameter
// before the controller creates an array volume.
func validateXFSFormatVersionParameter(version string) error {
	switch version {
	case "", gofsutil.XFSFormatVersionV4, gofsutil.XFSFormatVersionV5:
		return nil
	default:
		return fmt.Errorf(
			"invalid %s %q: valid values are %q, %q, or empty",
			KeyXFSFormatVersion,
			version,
			gofsutil.XFSFormatVersionV4,
			gofsutil.XFSFormatVersionV5,
		)
	}
}

// validatePowerFlexXFSFormatOptions applies the controller-side defense for
// raw V4 mkfs flags. gofsutil repeats this check at format time.
func validatePowerFlexXFSFormatOptions(fsType, version, formatOptions string) error {
	if (!strings.EqualFold(fsType, "xfs") && version == "") || formatOptions == "" {
		return nil
	}

	for _, suboption := range xfsMSuboptions(formatOptions) {
		key, value, _ := strings.Cut(suboption, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "crc") {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(value), "0") ||
			version == gofsutil.XFSFormatVersionV4 {
			return fmt.Errorf(
				"%w: %q; use %s: %q instead",
				gofsutil.ErrXFSv4FormatOptionRejected,
				suboption,
				KeyXFSFormatVersion,
				gofsutil.XFSFormatVersionV4,
			)
		}
	}
	return nil
}

// xfsMSuboptions extracts the comma-separated suboptions supplied to -m or
// -m<list>. It intentionally ignores unrelated mkfs flags.
func xfsMSuboptions(formatOptions string) []string {
	tokens := strings.Fields(formatOptions)
	var suboptions []string
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		switch {
		case token == "-m":
			if i+1 < len(tokens) {
				i++
				suboptions = append(suboptions, strings.Split(tokens[i], ",")...)
			}
		case strings.HasPrefix(token, "-m") && len(token) > len("-m"):
			suboptions = append(suboptions, strings.Split(strings.TrimPrefix(token, "-m"), ",")...)
		}
	}
	return suboptions
}

// buildXFSMountOptions copies mount flags and adds gofsutil's internal
// formatting tokens. gofsutil strips these tokens before invoking mount(8).
func buildXFSMountOptions(mountFlags []string, formatOptions, version string) []string {
	options := append([]string(nil), mountFlags...)
	if formatOptions != "" {
		options = append(options, gofsutil.FSFormatOptionPrefix+formatOptions)
	}
	if version != "" {
		options = append(options, gofsutil.XFSFormatVersionPrefix+version)
	}
	return options
}

// mapXFSFormatError translates shared-library format errors to CSI errors.
func mapXFSFormatError(err error, volumeID string) error {
	if err == nil {
		return nil
	}

	switch {
	case errors.Is(err, gofsutil.ErrXFSv4Unsupported):
		return status.Errorf(
			codes.FailedPrecondition,
			"XFS V4 unsupported for volume %s: this node is V5-only; remove %s:v4 to create V5 or migrate the volume",
			volumeID,
			KeyXFSFormatVersion,
		)
	case errors.Is(err, gofsutil.ErrXFSCapabilityUnknown):
		return status.Errorf(
			codes.FailedPrecondition,
			"XFS V4 support could not be determined for volume %s: no V4 volume was created or staged; remove %s:v4 or retry after fixing node capability detection: %v",
			volumeID,
			KeyXFSFormatVersion,
			err,
		)
	case errors.Is(err, gofsutil.ErrXFSv4FormatOptionRejected):
		return status.Errorf(
			codes.InvalidArgument,
			"XFS V4 format options rejected for volume %s: remove raw crc options and set %s:v4 instead: %v",
			volumeID,
			KeyXFSFormatVersion,
			err,
		)
	default:
		return status.Errorf(codes.Internal, "XFS format failed for volume %s: %v", volumeID, err)
	}
}

func mapAndEmitXFSFormatError(
	ctx context.Context,
	pvName string,
	volumeID string,
	err error,
) error {
	mapped := mapXFSFormatError(err, volumeID)
	if errors.Is(err, gofsutil.ErrXFSv4Unsupported) ||
		errors.Is(err, gofsutil.ErrXFSCapabilityUnknown) {
		emitXFSWarningEvent(
			ctx,
			pvName,
			volumeID,
			"XFSv4Unsupported",
			status.Convert(mapped).Message(),
		)
	}
	return mapped
}

// validateExistingXFS checks an existing XFS volume before fsck or mount.
func validateExistingXFS(
	ctx context.Context,
	devicePath string,
	filesystem string,
	pvName string,
	volumeID string,
) error {
	if !strings.EqualFold(filesystem, "xfs") {
		return nil
	}

	version, err := gofsutil.GetXFSFormatVersion(ctx, devicePath)
	if err != nil {
		return status.Errorf(
			codes.Internal,
			"could not determine XFS format for volume %s: %v",
			volumeID,
			err,
		)
	}
	if version != gofsutil.XFSFormatVersionV4 {
		return nil
	}

	capability, err := gofsutil.DetectNodeXFSCapability(ctx)
	if err != nil || capability == nil || !capability.SupportsV4 {
		if err == nil {
			err = gofsutil.ErrXFSv4Unsupported
		}
		message := fmt.Sprintf(
			"XFS V4 unsupported: volume %s uses V4 format, not supported on this V5-only node; see migration documentation to move to V5",
			volumeID,
		)
		if errors.Is(err, gofsutil.ErrXFSCapabilityUnknown) {
			message = fmt.Sprintf(
				"XFS V4 support could not be determined for volume %s: %v; no fsck or mount was attempted; fix node capability detection before retrying",
				volumeID,
				err,
			)
		}
		emitXFSWarningEvent(ctx, pvName, volumeID, "XFSv4Unsupported", message)
		return status.Error(codes.FailedPrecondition, message)
	}
	return nil
}

// emitXFSWarningEvent emits a PVC warning when the driver has enough metadata
// to identify one; otherwise it records the same information in the log.
func emitXFSWarningEvent(
	ctx context.Context,
	pvName string,
	volumeID string,
	reason string,
	message string,
) {
	fields := csmlog.Fields{
		"volumeID": volumeID,
		"pvName":   pvName,
		"reason":   reason,
	}
	csmlog.WithFields(fields).Warn(message)

	if (pvName == "" && volumeID == "") ||
		metadataRetrieverClient == nil ||
		mountFsCheckEventRecorder == nil {
		csmlog.WithFields(fields).Info("PVC event unavailable; warning retained in driver log")
		return
	}

	resp, err := metadataRetrieverClient.GetPVCLabelsByPVName(ctx, &retriever.GetPVCLabelsByPVNameRequest{
		PVName:       pvName,
		VolumeHandle: volumeID,
	})
	if err != nil || resp == nil || resp.PVCName == "" || resp.PVCNamespace == "" {
		if err != nil {
			csmlog.WithFields(fields).Warnf("could not resolve PVC for XFS warning: %v", err)
		} else {
			csmlog.WithFields(fields).Info("PVC reference unavailable; warning retained in driver log")
		}
		return
	}

	mountFsCheckEventRecorder.Event(
		&corev1.ObjectReference{
			Kind:      "PersistentVolumeClaim",
			Name:      resp.PVCName,
			Namespace: resp.PVCNamespace,
		},
		corev1.EventTypeWarning,
		reason,
		message,
	)
}
