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
	"os"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// PreflightNodeLabel is the label operators apply to target nodes.
	PreflightNodeLabel = "migration-preflight"
)

// jobWaitTimeout is how long to wait for each preflight Job to complete.
// Variable (not const) to allow test overrides.
var jobWaitTimeout = 120 * time.Second

// jobPollInterval is how often to check Job status.
var jobPollInterval = 2 * time.Second

// RunOrchestrator discovers nodes labeled "migration-preflight=true",
// creates one preflight Job per node (in batches if batchSize > 0), waits for
// all to complete, and prints an aggregate summary.
// This is the entrypoint for X_CSI_MODE=preflight-orchestrator.
//
// batchSize controls how many nodes are validated concurrently. When <= 0, all
// nodes are processed in a single batch (the previous default behavior).
func RunOrchestrator(ctx context.Context, clientset kubernetes.Interface, image, namespace, serviceAccount string, batchSize ...int) error {
	if clientset == nil {
		return fmt.Errorf("Kubernetes clientset is required for orchestrator mode")
	}

	fmt.Fprintf(os.Stdout, "=== Preflight Orchestrator ===\n")
	fmt.Fprintf(os.Stdout, "Discovering nodes with label: %s=true\n", PreflightNodeLabel)

	// Discover labeled nodes
	nodeList, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: PreflightNodeLabel + "=true",
	})
	if err != nil {
		return fmt.Errorf("failed to list nodes with label %s=true: %w", PreflightNodeLabel, err)
	}
	if len(nodeList.Items) == 0 {
		fmt.Fprintf(os.Stdout, "No nodes found with label %s=true. Nothing to do.\n", PreflightNodeLabel)
		fmt.Fprintf(os.Stdout, "Label nodes first: kubectl label node <name> %s=true\n", PreflightNodeLabel)
		return nil
	}

	var nodeNames []string
	for _, node := range nodeList.Items {
		nodeNames = append(nodeNames, node.Name)
	}
	fmt.Fprintf(os.Stdout, "Found %d node(s): %v\n\n", len(nodeNames), nodeNames)
	fmt.Fprintf(os.Stdout,
		"NOTE: if migration-preflight=true was added after the CSI node pods started, restart the CSI node pods before running this orchestrator; driver readiness annotations are written when the node pod initializes.\n\n")

	// Determine effective batch size.
	effectiveBatchSize := 0
	if len(batchSize) > 0 && batchSize[0] > 0 {
		effectiveBatchSize = batchSize[0]
	}

	// Split nodes into batches. When effectiveBatchSize <= 0 all nodes run in one batch.
	var batches [][]string
	if effectiveBatchSize > 0 {
		bo := NewBatchOrchestrator(effectiveBatchSize)
		batches = bo.CreateBatches(nodeNames)
		fmt.Fprintf(os.Stdout, "Batch size: %d (%d batch(es))\n\n", effectiveBatchSize, len(batches))
	} else {
		batches = [][]string{nodeNames}
	}

	jm := NewJobManager(image, serviceAccount, namespace)
	passCount, failCount, pendingCount := 0, 0, 0

	for batchIdx, batch := range batches {
		if len(batches) > 1 {
			fmt.Fprintf(os.Stdout, "--- Batch %d/%d (%d node(s)) ---\n", batchIdx+1, len(batches), len(batch))
		}

		// Create per-node preflight Jobs, tracking which nodes got a Job successfully.
		createFailed := make(map[string]bool)
		for _, nodeName := range batch {
			jobSpec := jm.BuildJobSpec(nodeName)
			// Clean up any existing Job with the same name first (idempotent re-run).
			// Use background propagation so prior pods are garbage-collected immediately
			// rather than left as orphans.
			//
			// Kubernetes Job deletion is asynchronous: the API server accepts the
			// DELETE request and returns 200 before the Job object (and its pods) are
			// fully removed. Creating the replacement Job immediately after a successful
			// Delete can therefore return AlreadyExists (HTTP 409). We must poll until
			// the object is gone regardless of whether Delete succeeded or errored.
			//
			// Three cases:
			//   • IsNotFound — Job never existed (first run); skip polling, go straight to Create.
			//   • nil (success) — Job existed and deletion was accepted; poll until gone.
			//   • other error — deletion may be in progress; poll and handle timeout.
			deleteErr := clientset.BatchV1().Jobs(namespace).Delete(ctx, jobSpec.Name, deleteOptions())
			if deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
				// Unexpected delete error; poll in case a previous deletion is in flight.
				if !waitForJobDeletion(ctx, clientset, namespace, jobSpec.Name) {
					fmt.Fprintf(os.Stderr, "ERROR: timed out waiting for existing Job %s to be deleted\n", jobSpec.Name)
					createFailed[nodeName] = true
					continue
				}
			} else if deleteErr == nil {
				// Delete accepted (nil error) — poll until the object is gone so Create
				// does not race with the asynchronous cascading deletion.
				if !waitForJobDeletion(ctx, clientset, namespace, jobSpec.Name) {
					fmt.Fprintf(os.Stderr, "ERROR: timed out waiting for deleted Job %s to disappear\n", jobSpec.Name)
					createFailed[nodeName] = true
					continue
				}
			}

			fmt.Fprintf(os.Stdout, "Creating Job: %s (node: %s)\n", jobSpec.Name, nodeName)
			_, err := clientset.BatchV1().Jobs(namespace).Create(ctx, jobSpec, metav1.CreateOptions{})
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR: Failed to create Job for node %s: %v\n", nodeName, err)
				createFailed[nodeName] = true
			}
		}

		// Wait for all Jobs in this batch to complete
		fmt.Fprintf(os.Stdout, "\nWaiting for Jobs to complete (timeout: %s)...\n", jobWaitTimeout)
		for _, nodeName := range batch {
			jobName := preflightJobName(nodeName)
			// Skip waiting for nodes whose Job was never created — count immediately as failed.
			if createFailed[nodeName] {
				fmt.Fprintf(os.Stdout, "  %-40s FAIL  (Job creation failed)\n", jobName)
				failCount++
				continue
			}
			status := waitForJob(ctx, clientset, namespace, jobName)

			// Read the host-checks annotation written by the Job.
			// We read AnnotationHostChecksStatus (not AnnotationStatus/FinalStatus) because at
			// this point the driver may not yet have written its liveness half — AnnotationStatus
			// would be "liveness-pending", which is not a failure, but also not a confirmed pass.
			//
			// H7 fix: only "pass" and "warn" are accepted as PASS. An empty or "pending"
			// annotation means the Job completed without writing its result — the clientset
			// failed or the Job was killed. Treat as PENDING, not PASS.
			nodeStatus := readNodeHostChecksStatus(ctx, clientset, nodeName)

			switch status {
			case "complete":
				switch nodeStatus {
				case string(Pass), string(Warn):
					fmt.Fprintf(os.Stdout, "  %-40s PASS (host checks: %s)\n", jobName, nodeStatus)
					passCount++
				case string(Fail):
					fmt.Fprintf(os.Stdout, "  %-40s FAIL  (checks: %s)\n", jobName, readNodeFailedChecks(ctx, clientset, nodeName))
					failCount++
				default:
					// empty / "pending" — Job exited 0 but wrote no annotation.
					fmt.Fprintf(os.Stdout, "  %-40s PENDING (Job complete but no annotation written — check Job logs)\n", jobName)
					pendingCount++
				}
			case "failed":
				fmt.Fprintf(os.Stdout, "  %-40s FAIL  (Job failed)\n", jobName)
				failCount++
			default:
				fmt.Fprintf(os.Stdout, "  %-40s PENDING (timeout)\n", jobName)
				pendingCount++
			}
		}
	}

	// Summary
	fmt.Fprintf(os.Stdout, "\n=== Summary ===\n")
	fmt.Fprintf(os.Stdout, "Total: %d | Pass: %d | Fail: %d | Pending: %d\n",
		len(nodeNames), passCount, failCount, pendingCount)

	if failCount > 0 || pendingCount > 0 {
		fmt.Fprintf(os.Stdout, "\nSome nodes failed preflight. Check per-node logs:\n")
		fmt.Fprintf(os.Stdout, "  kubectl logs job/%s -n %s\n", preflightJobName("<node-name>"), namespace)
		fmt.Fprintf(os.Stdout, "  kubectl describe node <node-name> | grep preflight\n")
		return fmt.Errorf("%d node(s) failed preflight", failCount+pendingCount)
	}

	// Host checks all passed. Additionally verify the NVMe driver annotation for
	// every node — the driver must have written AnnotationDriverStatus="pass" so
	// that the final combined status (AnnotationStatus) is "ready".
	// Without this check, a cluster can be declared migration-ready even when the
	// PowerFlex array is below version 4.0 or NVMe/TCP target discovery failed.
	driverFailCount := 0
	driverPendingCount := 0
	for _, nodeName := range nodeNames {
		driverStatus := readNodeDriverStatus(ctx, clientset, nodeName)
		switch driverStatus {
		case "pass":
			fmt.Fprintf(os.Stdout, "  %-40s driver: pass\n", nodeName)
		case "fail":
			fmt.Fprintf(os.Stdout, "  %-40s driver: FAIL — NVMe driver checks did not pass\n", nodeName)
			driverFailCount++
		default:
			// Empty or "pending" — driver has not yet written its half.
			fmt.Fprintf(os.Stdout, "  %-40s driver: PENDING — driver annotation not yet written (check driver pod logs)\n", nodeName)
			driverPendingCount++
		}
	}

	if driverFailCount > 0 {
		fmt.Fprintf(os.Stdout, "\n%d node(s) did not pass NVMe driver checks. Check driver pod logs:\n", driverFailCount)
		fmt.Fprintf(os.Stdout, "  kubectl logs -n <namespace> -l app=csi-vxflexos-node -c driver\n")
		fmt.Fprintf(os.Stdout, "  kubectl describe node <node-name> | grep preflight-driver\n")
		return fmt.Errorf("%d node(s) failed driver readiness", driverFailCount)
	}

	if driverPendingCount > 0 {
		fmt.Fprintf(os.Stdout, "\nHost checks passed, but driver readiness is pending on %d node(s).\n", driverPendingCount)
		fmt.Fprintf(os.Stdout, "Deploy or start the CSI node driver, then rerun the orchestrator.\n")
		// A missing driver annotation means the driver has not run yet; it is
		// not a failed driver check. Exit successfully so a preflight
		// orchestrator deployed before the CSI driver does not enter Error.
		return nil
	}

	fmt.Fprintf(os.Stdout, "\nAll nodes passed. Ready for SDC-to-NVMe/TCP migration.\n")
	return nil
}

// waitForJobDeletion polls until the named Job is gone or the 30 s hard
// deadline expires. Kubernetes Job deletion is asynchronous — the API server
// sets deletionTimestamp and cascades pod termination in the background, so
// calling Create immediately after Delete returns HTTP 409 AlreadyExists.
// Polling with IsNotFound is the idiomatic Kubernetes remedy.
func waitForJobDeletion(ctx context.Context, cs kubernetes.Interface, namespace, jobName string) bool {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_, err := cs.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(jobPollInterval):
		}
	}
	return false
}

// waitForJob polls a Job until it completes, fails, or times out.
// It respects ctx cancellation between poll intervals.
func waitForJob(ctx context.Context, cs kubernetes.Interface, namespace, jobName string) string {
	deadline := time.Now().Add(jobWaitTimeout)
	for time.Now().Before(deadline) {
		job, err := cs.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if err == nil {
			for _, cond := range job.Status.Conditions {
				if cond.Type == batchv1.JobComplete && cond.Status == "True" {
					return "complete"
				}
				if cond.Type == batchv1.JobFailed && cond.Status == "True" {
					return "failed"
				}
			}
		}
		// Wait for the poll interval or context cancellation, whichever comes first.
		select {
		case <-ctx.Done():
			return "timeout"
		case <-time.After(jobPollInterval):
		}
	}
	return "timeout"
}

// readNodeHostChecksStatus reads the host-checks-status annotation from a Node.
// This is the Job's own verdict (kernel, nvme-cli, multipath) — distinct from the
// combined FinalStatus (AnnotationStatus) which also incorporates driver liveness.
func readNodeHostChecksStatus(ctx context.Context, cs kubernetes.Interface, nodeName string) string {
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil || node.Annotations == nil {
		return ""
	}
	return node.Annotations[AnnotationHostChecksStatus]
}

// readNodeDriverStatus reads the NVMe driver startup annotation from a Node.
// Returns "pass", "fail", or "" (pending / annotation absent).
func readNodeDriverStatus(ctx context.Context, cs kubernetes.Interface, nodeName string) string {
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil || node.Annotations == nil {
		return ""
	}
	return node.Annotations[AnnotationDriverStatus]
}

// readNodeFailedChecks reads the preflight-failed annotation from a Node.
func readNodeFailedChecks(ctx context.Context, cs kubernetes.Interface, nodeName string) string {
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil || node.Annotations == nil {
		return ""
	}
	return node.Annotations[AnnotationFailed]
}
