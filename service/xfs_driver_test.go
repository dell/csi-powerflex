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
	"testing"

	"github.com/dell/csi-metadata-retriever/retriever"
	"github.com/dell/gofsutil"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/record"
)

func TestValidateXFSFormatVersionParameter(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "absent", value: ""},
		{name: "v4", value: gofsutil.XFSFormatVersionV4},
		{name: "v5", value: gofsutil.XFSFormatVersionV5},
		{name: "uppercase v4", value: "V4", wantErr: true},
		{name: "uppercase v5", value: "V5", wantErr: true},
		{name: "v3", value: "v3", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateXFSFormatVersionParameter(tt.value)
			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), gofsutil.XFSFormatVersionV4)
				assert.Contains(t, err.Error(), gofsutil.XFSFormatVersionV5)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestValidatePowerFlexXFSFormatOptions(t *testing.T) {
	tests := []struct {
		name       string
		fsType     string
		version    string
		formatOpts string
		wantErr    bool
		wantMsg    string
	}{
		{
			name:       "crc zero separated",
			fsType:     "xfs",
			formatOpts: "-m crc=0",
			wantErr:    true,
			wantMsg:    `use xfsFormatVersion: "v4" instead`,
		},
		{name: "crc zero attached", fsType: "xfs", formatOpts: "-mcrc=0", wantErr: true},
		{name: "crc zero in list", fsType: "xfs", formatOpts: "-m finobt=0,crc=0", wantErr: true},
		{name: "crc shorthand with v5", fsType: "xfs", version: "v5", formatOpts: "-m crc"},
		{name: "crc shorthand with default version", fsType: "xfs", formatOpts: "-m crc"},
		{name: "crc suboption with v4", fsType: "xfs", version: "v4", formatOpts: "-m crc=1", wantErr: true},
		{name: "empty fs type with explicit v4", version: "v4", formatOpts: "-m crc=0", wantErr: true},
		{name: "crc one without v4", fsType: "xfs", version: "v5", formatOpts: "-m crc=1"},
		{name: "ext4 ignores xfs flags", fsType: "ext4", formatOpts: "-m crc=0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePowerFlexXFSFormatOptions(tt.fsType, tt.version, tt.formatOpts)
			if tt.wantErr {
				assert.Error(t, err)
				assert.True(t, errors.Is(err, gofsutil.ErrXFSv4FormatOptionRejected))
				if tt.wantMsg != "" {
					assert.Contains(t, err.Error(), tt.wantMsg)
				}
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestBuildXFSMountOptions(t *testing.T) {
	options := buildXFSMountOptions(
		[]string{"nouuid"},
		"-L MyVolume",
		gofsutil.XFSFormatVersionV4,
	)

	assert.Equal(t, []string{
		"nouuid",
		gofsutil.FSFormatOptionPrefix + "-L MyVolume",
		gofsutil.XFSFormatVersionPrefix + gofsutil.XFSFormatVersionV4,
	}, options)
}

func TestMapXFSFormatError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code codes.Code
	}{
		{
			name: "unsupported",
			err:  gofsutil.ErrXFSv4Unsupported,
			code: codes.FailedPrecondition,
		},
		{
			name: "unknown",
			err:  gofsutil.ErrXFSCapabilityUnknown,
			code: codes.FailedPrecondition,
		},
		{
			name: "raw format option",
			err:  gofsutil.ErrXFSv4FormatOptionRejected,
			code: codes.InvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mapped := mapXFSFormatError(tt.err, "volume-1")
			assert.Equal(t, tt.code, status.Code(mapped))
			assert.Contains(t, mapped.Error(), "XFS V4")
			assert.Contains(t, mapped.Error(), "volume-1")
		})
	}
}

func TestMapXFSFormatError_NilAndGeneric(t *testing.T) {
	assert.NoError(t, mapXFSFormatError(nil, "volume-1"))

	mapped := mapXFSFormatError(errors.New("format failed"), "volume-1")
	assert.Equal(t, codes.Internal, status.Code(mapped))
	assert.Contains(t, mapped.Error(), "format failed")
}

func TestMapAndEmitXFSFormatErrorWithoutPVCMetadata(t *testing.T) {
	mapped := mapAndEmitXFSFormatError(
		context.Background(),
		"",
		"volume-1",
		gofsutil.ErrXFSv4Unsupported,
	)

	assert.Equal(t, codes.FailedPrecondition, status.Code(mapped))
	assert.Contains(t, mapped.Error(), "XFS V4")
	assert.Contains(t, mapped.Error(), "volume-1")
}

func TestValidateExistingXFS_NonXFS(t *testing.T) {
	err := validateExistingXFS(
		context.Background(),
		"/dev/does-not-matter",
		"ext4",
		"",
		"volume-1",
	)

	assert.NoError(t, err)
}

func TestValidateExistingXFS_InvalidDevice(t *testing.T) {
	gofsutil.UseMockFS()
	previousErrorMode := gofsutil.GOFSMock.InduceGetXFSFormatVersionError
	gofsutil.GOFSMock.InduceGetXFSFormatVersionError = true
	defer func() {
		gofsutil.GOFSMock.InduceGetXFSFormatVersionError = previousErrorMode
	}()

	err := validateExistingXFS(
		context.Background(),
		"/dev/does-not-exist",
		"xfs",
		"",
		"volume-1",
	)

	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Contains(t, err.Error(), "could not determine XFS format")
	assert.Contains(t, err.Error(), "volume-1")
}

func TestValidateExistingXFS_VersionAndCapability(t *testing.T) {
	gofsutil.UseMockFS()
	tests := []struct {
		name            string
		version         string
		capability      *gofsutil.XFSCapability
		detectError     bool
		wantCode        codes.Code
		wantMessagePart string
	}{
		{
			name:     "v5 volume",
			version:  gofsutil.XFSFormatVersionV5,
			wantCode: codes.OK,
		},
		{
			name:       "v4 volume on capable node",
			version:    gofsutil.XFSFormatVersionV4,
			capability: &gofsutil.XFSCapability{SupportsV4: true, SupportsV5: true},
			wantCode:   codes.OK,
		},
		{
			name:            "v4 volume on unsupported node",
			version:         gofsutil.XFSFormatVersionV4,
			capability:      &gofsutil.XFSCapability{SupportsV4: false, SupportsV5: true},
			wantCode:        codes.FailedPrecondition,
			wantMessagePart: "XFS V4 unsupported",
		},
		{
			name:            "v4 volume with unknown capability",
			version:         gofsutil.XFSFormatVersionV4,
			detectError:     true,
			wantCode:        codes.FailedPrecondition,
			wantMessagePart: "support could not be determined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previousVersion := gofsutil.GOFSMockXFSFormatVersion
			previousCapability := gofsutil.GOFSMockXFSCapability
			previousDetectError := gofsutil.GOFSMock.InduceDetectXFSCapabilityError
			gofsutil.GOFSMockXFSFormatVersion = tt.version
			gofsutil.GOFSMockXFSCapability = tt.capability
			gofsutil.GOFSMock.InduceDetectXFSCapabilityError = tt.detectError
			defer func() {
				gofsutil.GOFSMockXFSFormatVersion = previousVersion
				gofsutil.GOFSMockXFSCapability = previousCapability
				gofsutil.GOFSMock.InduceDetectXFSCapabilityError = previousDetectError
			}()

			err := validateExistingXFS(
				context.Background(),
				"/dev/test",
				"xfs",
				"",
				"volume-1",
			)

			assert.Equal(t, tt.wantCode, status.Code(err))
			if tt.wantMessagePart == "" {
				assert.NoError(t, err)
			} else {
				assert.Contains(t, err.Error(), tt.wantMessagePart)
			}
		})
	}
}

func TestHandlePrivFSMount_ReadOnlyRejectsUnsupportedV4(t *testing.T) {
	gofsutil.UseMockFS()
	previousFormat := gofsutil.GOFSMock.InduceGetDiskFormatType
	previousVersion := gofsutil.GOFSMockXFSFormatVersion
	previousCapability := gofsutil.GOFSMockXFSCapability
	previousProbeError := gofsutil.GOFSMock.InduceDetectXFSCapabilityError
	defer func() {
		gofsutil.GOFSMock.InduceGetDiskFormatType = previousFormat
		gofsutil.GOFSMockXFSFormatVersion = previousVersion
		gofsutil.GOFSMockXFSCapability = previousCapability
		gofsutil.GOFSMock.InduceDetectXFSCapabilityError = previousProbeError
	}()

	gofsutil.GOFSMock.InduceGetDiskFormatType = "xfs"
	gofsutil.GOFSMockXFSFormatVersion = gofsutil.XFSFormatVersionV4
	gofsutil.GOFSMockXFSCapability = &gofsutil.XFSCapability{
		SupportsV4: false,
		SupportsV5: true,
	}
	gofsutil.GOFSMock.InduceDetectXFSCapabilityError = false

	err := handlePrivFSMount(
		context.Background(),
		&csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
		},
		&Device{FullPath: "/dev/test"},
		nil,
		"xfs",
		"/mnt/test",
		"",
		"",
		"pv-1",
		"volume-1",
	)

	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "XFS V4 unsupported")
}

func TestEmitXFSWarningEvent_RecordsPVCWarning(t *testing.T) {
	previousClient := metadataRetrieverClient
	previousRecorder := mountFsCheckEventRecorder
	defer func() {
		metadataRetrieverClient = previousClient
		mountFsCheckEventRecorder = previousRecorder
	}()

	mockClient := &mockMetadataRetrieverClient{}
	mockClient.On("GetPVCLabelsByPVName", mock.Anything, mock.Anything).
		Return(&retriever.GetPVCLabelsByPVNameResponse{
			PVCName:      "pvc-1",
			PVCNamespace: "namespace-1",
		}, nil)
	metadataRetrieverClient = mockClient
	recorder := record.NewFakeRecorder(1)
	mountFsCheckEventRecorder = recorder

	emitXFSWarningEvent(
		context.Background(),
		"pv-1",
		"volume-1",
		"XFSv4Unsupported",
		"XFS V4 is unsupported on this node",
	)

	event := <-recorder.Events
	assert.Contains(t, event, "Warning XFSv4Unsupported")
	assert.Contains(t, event, "XFS V4 is unsupported on this node")
	mockClient.AssertExpectations(t)
}

func TestEmitXFSWarningEvent_PVCLookupFailureDoesNotEmitEvent(t *testing.T) {
	previousClient := metadataRetrieverClient
	previousRecorder := mountFsCheckEventRecorder
	defer func() {
		metadataRetrieverClient = previousClient
		mountFsCheckEventRecorder = previousRecorder
	}()

	mockClient := &mockMetadataRetrieverClient{}
	mockClient.On("GetPVCLabelsByPVName", mock.Anything, mock.Anything).
		Return(nil, errors.New("metadata lookup failed"))
	metadataRetrieverClient = mockClient
	mountFsCheckEventRecorder = record.NewFakeRecorder(1)

	emitXFSWarningEvent(
		context.Background(),
		"pv-1",
		"volume-1",
		"XFSv4Unsupported",
		"XFS V4 is unsupported on this node",
	)

	mockClient.AssertExpectations(t)
}

func TestEmitXFSWarningEvent_EmptyPVNameUsesVolumeHandle(t *testing.T) {
	previousClient := metadataRetrieverClient
	previousRecorder := mountFsCheckEventRecorder
	defer func() {
		metadataRetrieverClient = previousClient
		mountFsCheckEventRecorder = previousRecorder
	}()

	mockClient := &mockMetadataRetrieverClient{}
	mockClient.On(
		"GetPVCLabelsByPVName",
		mock.Anything,
		mock.MatchedBy(func(req *retriever.GetPVCLabelsByPVNameRequest) bool {
			return req.PVName == "" && req.VolumeHandle == "volume-1"
		}),
	).Return(&retriever.GetPVCLabelsByPVNameResponse{
		PVCName:      "pvc-1",
		PVCNamespace: "namespace-1",
	}, nil)
	metadataRetrieverClient = mockClient
	recorder := record.NewFakeRecorder(1)
	mountFsCheckEventRecorder = recorder

	emitXFSWarningEvent(
		context.Background(),
		"",
		"volume-1",
		"XFSv4Unsupported",
		"XFS V4 is unsupported on this node",
	)

	assert.Contains(t, <-recorder.Events, "Warning XFSv4Unsupported")
	mockClient.AssertExpectations(t)
}
