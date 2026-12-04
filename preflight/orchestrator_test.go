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
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRunOrchestrator_NoLabeledNodes(t *testing.T) {
	cs := fake.NewSimpleClientset()
	err := RunOrchestrator(context.Background(), cs, "img:v1", "ns", "sa")
	assert.NoError(t, err, "no labeled nodes should succeed with no-op")
}

func TestRunOrchestrator_DiscoversLabeledNodes(t *testing.T) {
	// Use short timeout for tests
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 100 * time.Millisecond
	jobPollInterval = 10 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1", Labels: map[string]string{"migration-preflight": "true"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w2", Labels: map[string]string{"migration-preflight": "true"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w3"}}, // not labeled
	)

	// RunOrchestrator creates Jobs but they won't actually run in a fake client.
	// We just verify it creates the right number of Jobs and doesn't error on creation.
	err := RunOrchestrator(context.Background(), cs, "img:v1", "ns", "sa")
	// Will error because Jobs never complete (timeout), but Jobs should be created
	assert.Error(t, err, "should fail because Jobs timeout in test")

	// Verify 2 Jobs were created (not 3)
	jobs, listErr := cs.BatchV1().Jobs("ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, listErr)
	assert.Len(t, jobs.Items, 2)
	names := map[string]bool{}
	for _, j := range jobs.Items {
		names[j.Name] = true
	}
	assert.True(t, names["preflight-w1"])
	assert.True(t, names["preflight-w2"])
}

func TestRunOrchestrator_RemindsOperatorToRestartDriverPods(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 1 * time.Millisecond
	jobPollInterval = 1 * time.Millisecond
	defer func() {
		jobWaitTimeout = origTimeout
		jobPollInterval = origPoll
	}()

	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "worker-01",
			Labels: map[string]string{PreflightNodeLabel: "true"},
		},
	})

	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer
	runErr := RunOrchestrator(context.Background(), cs, "img:v1", "ns", "sa")
	require.NoError(t, writer.Close())
	os.Stdout = oldStdout
	output, readErr := io.ReadAll(reader)
	require.NoError(t, readErr)
	require.NoError(t, reader.Close())

	assert.Error(t, runErr, "the fake Job never completes")
	assert.Contains(t, string(output), "restart the CSI node pods before running this orchestrator")
}

func TestRunOrchestrator_NilClientset(t *testing.T) {
	err := RunOrchestrator(context.Background(), nil, "img", "ns", "sa")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "clientset is required")
}

func TestReadNodePreflightStatus(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Annotations: map[string]string{
				AnnotationHostChecksStatus: "pass",
			},
		},
	})

	status := readNodeHostChecksStatus(context.Background(), cs, "w1")
	assert.Equal(t, "pass", status)
}

func TestReadNodePreflightStatus_NoAnnotations(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "w1"},
	})
	status := readNodeHostChecksStatus(context.Background(), cs, "w1")
	assert.Empty(t, status)
}

func TestReadNodeDriverStatus(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w1",
			Annotations: map[string]string{
				AnnotationDriverStatus: "pass",
			},
		},
	})
	assert.Equal(t, "pass", readNodeDriverStatus(context.Background(), cs, "w1"))
	assert.Empty(t, readNodeDriverStatus(context.Background(), cs, "missing"))
}

func TestWaitForJobDeletion_WhenJobAbsent(t *testing.T) {
	origPoll := jobPollInterval
	jobPollInterval = time.Millisecond
	defer func() { jobPollInterval = origPoll }()

	cs := fake.NewSimpleClientset()
	assert.True(t, waitForJobDeletion(context.Background(), cs, "ns", "missing"))
}

func TestWaitForJob_Timeout(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 50 * time.Millisecond
	jobPollInterval = 10 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	cs := fake.NewSimpleClientset()
	status := waitForJob(context.Background(), cs, "ns", "nonexistent")
	assert.Equal(t, "timeout", status)
}

// TestReadNodeFailedChecks exercises the readNodeFailedChecks function directly.
func TestReadNodeFailedChecks(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "w-fail",
			Annotations: map[string]string{
				AnnotationFailed: "kernel-modules,nvme-cli",
			},
		},
	})
	checks := readNodeFailedChecks(context.Background(), cs, "w-fail")
	assert.Equal(t, "kernel-modules,nvme-cli", checks)
}

func TestReadNodeFailedChecks_NoAnnotations(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "w-clean"},
	})
	checks := readNodeFailedChecks(context.Background(), cs, "w-clean")
	assert.Empty(t, checks)
}

func TestReadNodeFailedChecks_NodeNotFound(t *testing.T) {
	cs := fake.NewSimpleClientset()
	checks := readNodeFailedChecks(context.Background(), cs, "ghost-node")
	assert.Empty(t, checks)
}

// TestRunOrchestrator_JobCompletesWithFail exercises the branch where a Job reaches
// "complete" status (Kubernetes JobComplete condition = True) but the node annotation
// reports "fail".  This exercises the readNodeFailedChecks call in RunOrchestrator.
func TestRunOrchestrator_JobCompletesWithFail(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	// Keep poll tight; the fake client answers immediately.
	jobWaitTimeout = 2 * time.Second
	jobPollInterval = 10 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	const ns = "test-ns"
	const nodeName = "w-fail-node"
	const jobName = "preflight-" + nodeName

	// Pre-create the Node with a "fail" preflight annotation.
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{"migration-preflight": "true"},
			Annotations: map[string]string{
				AnnotationStatus: "fail",
				AnnotationFailed: "kernel-modules",
			},
		},
	}
	// Pre-create the Job with JobComplete condition True so waitForJob returns "complete".
	completedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: ns},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:   batchv1.JobComplete,
				Status: "True",
			}},
		},
	}
	cs := fake.NewSimpleClientset(node, completedJob)

	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")
	// failCount == 1 → error expected.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node(s) failed preflight")
}

func TestRunOrchestrator_CompletedJobWithoutHostAnnotationIsPending(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 2 * time.Second
	jobPollInterval = 10 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	const ns = "test-ns"
	const nodeName = "w-no-annotation"

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{"migration-preflight": "true"},
		},
	}
	cs := fake.NewSimpleClientset(node)
	cs.Fake.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ca := action.(k8stesting.CreateAction)
		job := ca.GetObject().(*batchv1.Job)
		job.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: "True",
		}}
		_ = cs.Tracker().Add(job)
		return true, job, nil
	})

	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node(s) failed preflight")
}

// TestWaitForJob_ContextCancelled verifies that waitForJob returns "timeout" immediately
// when the context is cancelled instead of spinning until the wall-clock deadline.
func TestWaitForJob_ContextCancelled(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 10 * time.Second // large wall-clock timeout
	jobPollInterval = 100 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	cs := fake.NewSimpleClientset()
	start := time.Now()
	status := waitForJob(ctx, cs, "ns", "some-job")
	elapsed := time.Since(start)

	assert.Equal(t, "timeout", status)
	// Should return quickly (well under the 10s wall-clock timeout).
	assert.Less(t, elapsed, 2*time.Second, "cancellation should short-circuit the poll loop")
}

// TestRunOrchestrator_JobCreationFailure verifies that a node whose Job fails to
// create is counted as an immediate failure without spending the full Job wait timeout.
func TestRunOrchestrator_JobCreationFailure(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 10 * time.Second // large — would cause the test to hang if reached
	jobPollInterval = 50 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	const ns = "test-ns"
	const nodeName = "w-create-fail"

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{"migration-preflight": "true"},
		},
	}
	cs := fake.NewSimpleClientset(node)

	// Inject a reactor that rejects all batch/v1 Job Create calls with a server error.
	cs.Fake.PrependReactor("create", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.NewInternalError(fmt.Errorf("simulated API server error"))
	})

	start := time.Now()
	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")
	elapsed := time.Since(start)

	// Creation failure must count as failCount=1 → orchestrator returns error.
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node(s) failed preflight")
	// Must NOT block for the 10 s timeout: the fix skips waitForJob when creation failed.
	assert.Less(t, elapsed, 2*time.Second,
		"orchestrator should NOT wait the full job timeout when Job creation fails; elapsed=%s", elapsed)
}

// TestRunOrchestrator_JobCompletesQuickly verifies that when a Job reaches "Complete"
// before the wall-clock deadline, the orchestrator returns quickly without spinning.
func TestRunOrchestrator_JobCompletesQuickly(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = 10 * time.Second
	jobPollInterval = 20 * time.Millisecond
	defer func() { jobWaitTimeout = origTimeout; jobPollInterval = origPoll }()

	const ns = "test-ns"
	const nodeName = "w-quick"
	const jobName = "preflight-" + nodeName

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{"migration-preflight": "true"},
			Annotations: map[string]string{
				AnnotationHostChecksStatus: "pass",
				// AnnotationDriverStatus must also be "pass" — RunOrchestrator
				// now verifies both halves before declaring migration readiness.
				AnnotationDriverStatus: "pass",
			},
		},
	}
	cs := fake.NewSimpleClientset(node)

	// After the orchestrator creates the Job, patch it to have a Complete condition
	// so the first poll returns "complete".
	cs.Fake.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ca := action.(k8stesting.CreateAction)
		job := ca.GetObject().(*batchv1.Job)
		job.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: "True",
		}}
		gvr := schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
		_ = cs.Tracker().Add(job)
		_ = cs.Tracker().Update(gvr, job, ns)
		return true, job, nil
	})

	start := time.Now()
	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")
	elapsed := time.Since(start)

	assert.NoError(t, err, "node with passing host-checks and completed Job should pass")
	assert.Less(t, elapsed, 3*time.Second, "should not wait the full 10 s timeout; elapsed=%s", elapsed)
	_ = jobName // suppress unused warning
}

func TestRunOrchestrator_DriverNotStartedIsPendingNotError(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = time.Second
	jobPollInterval = time.Millisecond
	defer func() {
		jobWaitTimeout = origTimeout
		jobPollInterval = origPoll
	}()

	const ns = "test-ns"
	const nodeName = "w-driver-not-started"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{PreflightNodeLabel: "true"},
			Annotations: map[string]string{
				AnnotationHostChecksStatus: "pass",
			},
		},
	}
	cs := fake.NewSimpleClientset(node)

	cs.Fake.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		job.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: "True",
		}}
		if err := cs.Tracker().Add(job); err != nil {
			return true, nil, err
		}
		return true, job, nil
	})

	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")

	assert.NoError(t, err,
		"missing driver annotation means the driver has not started yet and must remain pending, not Error")
}

func TestRunOrchestrator_DriverFailureIsError(t *testing.T) {
	origTimeout := jobWaitTimeout
	origPoll := jobPollInterval
	jobWaitTimeout = time.Second
	jobPollInterval = time.Millisecond
	defer func() {
		jobWaitTimeout = origTimeout
		jobPollInterval = origPoll
	}()

	const ns = "test-ns"
	const nodeName = "w-driver-failed"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{PreflightNodeLabel: "true"},
			Annotations: map[string]string{
				AnnotationHostChecksStatus: "pass",
				AnnotationDriverStatus:     "fail",
			},
		},
	}
	cs := fake.NewSimpleClientset(node)

	cs.Fake.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		job.Status.Conditions = []batchv1.JobCondition{{
			Type: batchv1.JobComplete, Status: "True",
		}}
		if err := cs.Tracker().Add(job); err != nil {
			return true, nil, err
		}
		return true, job, nil
	})

	err := RunOrchestrator(context.Background(), cs, "img:v1", ns, "sa")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed driver readiness")
}
