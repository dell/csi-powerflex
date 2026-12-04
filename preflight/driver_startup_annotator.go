// Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package preflight

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// MigrationLabel is owned by the operator. The driver only reads it.
const MigrationLabel = "migration-preflight"

// DriverStartupAnnotator publishes the result of the driver's existing startup
// probe once. It intentionally has no collector/tick method.
type DriverStartupAnnotator struct {
	clientset kubernetes.Interface
	nodeName  string
}

func NewDriverStartupAnnotator(clientset kubernetes.Interface, nodeName string) *DriverStartupAnnotator {
	return &DriverStartupAnnotator{clientset: clientset, nodeName: nodeName}
}

func (a *DriverStartupAnnotator) HasMigrationLabel(ctx context.Context) (bool, error) {
	node, err := a.clientset.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("get node %s: %w", a.nodeName, err)
	}
	return node.Labels[MigrationLabel] == "true", nil
}

// WriteDriverAnnotations writes driver-owned annotations and recomputes the
// combined status without touching Job-owned host annotations.
//
// Uses a two-step approach: Get the current host-checks annotation to compute
// the combined FinalStatus, then apply only the driver-owned keys via a JSON
// merge-patch. The merge-patch is conflict-safe — it modifies only the targeted
// annotation keys and cannot overwrite the Job's host-checks annotations that
// are written via a separate merge-patch from AnnotationWriter.
func (a *DriverStartupAnnotator) WriteDriverAnnotations(ctx context.Context, pass bool, reason string) error {
	// Read the current node to pick up the Job's host-checks annotation for
	// FinalStatus computation. A single Get is sufficient — the merge-patch
	// below is conflict-safe and does not need a retry loop.
	node, err := a.clientset.CoreV1().Nodes().Get(ctx, a.nodeName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %s: %w", a.nodeName, err)
	}
	hostStatus := ""
	if node.Annotations != nil {
		hostStatus = node.Annotations[AnnotationHostChecksStatus]
	}

	status := string(Fail)
	if pass {
		status = string(Pass)
	}
	finalStatus := string(ComputeFinalStatus(hostStatus, status))

	// Build annotation patch — only driver-owned keys are included.
	// AnnotationDriverReason is set to null (deleted) on pass, or to the
	// reason string on failure. Setting a key to null in a merge-patch deletes it.
	annotations := map[string]interface{}{
		AnnotationDriverStatus:    status,
		AnnotationDriverTimestamp: time.Now().UTC().Format(time.RFC3339),
		AnnotationStatus:          finalStatus,
		AnnotationDriverReason:    nil, // delete by default
	}
	if !pass {
		annotations[AnnotationDriverReason] = reason
	}

	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": annotations,
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal driver annotation patch for node %s: %w", a.nodeName, err)
	}
	_, err = a.clientset.CoreV1().Nodes().Patch(ctx, a.nodeName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch node %s driver annotations: %w", a.nodeName, err)
	}
	return nil
}

// ClearStaleAnnotations prevents a previous ready result from remaining current
// after the operator removes the migration label. Job annotations remain historical.
// Uses a merge-patch with null values to delete only the driver-owned keys without
// touching Job-owned host-checks annotations.
func (a *DriverStartupAnnotator) ClearStaleAnnotations(ctx context.Context) error {
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				AnnotationDriverStatus:    nil,
				AnnotationDriverTimestamp: nil,
				AnnotationDriverReason:    nil,
				AnnotationStatus:          nil,
			},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal clear-annotations patch for node %s: %w", a.nodeName, err)
	}
	_, err = a.clientset.CoreV1().Nodes().Patch(ctx, a.nodeName, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patch node %s to clear driver annotations: %w", a.nodeName, err)
	}
	return nil
}
