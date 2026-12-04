//Copyright © 2019-2026 Dell Inc. or its subsidiaries. All Rights Reserved.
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
//go:generate go generate ./core

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/dell/csi-powerflex/v2/k8sutils"
	"github.com/dell/csi-powerflex/v2/preflight"
	"github.com/dell/csi-powerflex/v2/provider"
	"github.com/dell/csi-powerflex/v2/service"
	"github.com/dell/gocsi"
)

var flags struct {
	arrayConfigfile         *string
	driverConfigParamsfile  *string
	enableLeaderElection    *bool
	leaderElectionNamespace *string
	kubeconfig              *string
}

var ManifestSemver string

// main is ignored when this package is built as a go plug-in
func main() {
	setEnvsFunc()
	initFlagsFunc()

	// Preflight mode runs independently — it does not need array config,
	// driver config params, or the CSI gRPC server. Check it before
	// checkConfigsFunc so the Job doesn't need --array-config flags.
	if done, err := preflightCheckFunc(); done {
		if err != nil {
			forceExit()
		}
		return
	}

	if ManifestSemver != "" {
		service.ManifestSemver = ManifestSemver
		service.Manifest["semver"] = ManifestSemver
	}

	err := checkConfigsFunc()
	if err != nil {
		forceExit()
	}

	done, err := preInitCheckFunc()
	if err != nil {
		forceExit()
	}
	if done {
		return // main loop is finished, return here
	}

	err = driverRunFunc()
	if err != nil {
		forceExit()
	}
}

var checkConfigsFunc = func() error {
	if *flags.arrayConfigfile == "" {
		fmt.Fprintf(os.Stderr, "array-config argument is mandatory")
		return errors.New("missing param")
	}

	if *flags.driverConfigParamsfile == "" {
		fmt.Fprintf(os.Stderr, "driver-config-params argument is mandatory")
		return errors.New("missing param")
	}
	service.ArrayConfigFile = *flags.arrayConfigfile
	service.DriverConfigParamsFile = *flags.driverConfigParamsfile
	service.KubeConfig = *flags.kubeconfig
	return nil
}

// preflightCheckFunc handles the preflight mode early — before config validation.
// Preflight does not need --driver-config-params or leader election.
// It runs host-level checks (kernel modules, nvme-cli, multipath) and reads the
// CSI driver's array-level check results from CSINode topology keys.
// Returns (true, nil) on success, (true, err) on failure, (false, nil) to continue.
var preflightCheckFunc = func() (bool, error) {
	mode := os.Getenv(gocsi.EnvVarMode)

	switch mode {
	case "preflight":
		// Per-node preflight: runs host-level checks + reads driver array status.
		// Created by the orchestrator Job — one per target node.
		fmt.Fprintf(os.Stdout, "PowerFlex CSI Plugin starting in preflight validation mode.\n")

		nodeName := os.Getenv(service.EnvKubeNodeName)
		if nodeName == "" {
			fmt.Fprintf(os.Stderr, "ERROR: X_CSI_POWERFLEX_KUBE_NODE_NAME must be set for preflight mode\n")
			return true, fmt.Errorf("node name is required for preflight mode")
		}

		// H7 fix: a clientset failure must be fatal in preflight mode.
		// Without a clientset the Job exits 0 having written no annotations,
		// which the orchestrator would score as PASS (empty annotation) if we
		// kept the old WARNING-and-continue path.
		if err := k8sutils.CreateKubeClientSet(); err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: Could not create Kubernetes clientset: %v\n", err)
			return true, fmt.Errorf("failed to create Kubernetes clientset for preflight mode: %w", err)
		}

		ctx := context.Background()
		if err := preflight.RunPreflight(ctx, nodeName, k8sutils.Clientset); err != nil {
			return true, fmt.Errorf("preflight validation failed: %w", err)
		}
		return true, nil

	case "preflight-orchestrator":
		// Orchestrator mode: discovers labeled nodes, creates per-node Jobs, waits, reports.
		// This is what the customer applies — one Job that handles everything.
		fmt.Fprintf(os.Stdout, "PowerFlex CSI Plugin starting in preflight orchestrator mode.\n")

		if err := k8sutils.CreateKubeClientSet(); err != nil {
			return true, fmt.Errorf("failed to create Kubernetes clientset: %w", err)
		}

		// Read own pod's image so child Jobs use the same image automatically.
		namespace := os.Getenv(service.EnvDriverNamespace)
		if namespace == "" {
			namespace = "vxflexos"
		}
		// The image is the same binary we're running in — the child Jobs need it.
		// CSI_DRIVER_IMAGE must be set in the Job YAML (see samples/preflight/preflight-job.yaml).
		image := os.Getenv("CSI_DRIVER_IMAGE")
		if image == "" {
			fmt.Fprintf(os.Stderr, "ERROR: CSI_DRIVER_IMAGE must be set for preflight-orchestrator mode\n")
			return true, fmt.Errorf("CSI_DRIVER_IMAGE is required")
		}
		sa := os.Getenv("CSI_SERVICE_ACCOUNT")
		if sa == "" {
			sa = "vxflexos-preflight"
		}

		// Read optional batch size (FR-PREFLIGHT-9: configurable concurrency).
		var orchBatchSize int
		if bs := os.Getenv("CSI_PREFLIGHT_BATCH_SIZE"); bs != "" {
			if v, parseErr := strconv.Atoi(bs); parseErr == nil && v > 0 {
				orchBatchSize = v
			}
		}

		ctx := context.Background()
		if err := preflight.RunOrchestrator(ctx, k8sutils.Clientset, image, namespace, sa, orchBatchSize); err != nil {
			return true, fmt.Errorf("preflight orchestrator failed: %w", err)
		}
		return true, nil

	default:
		return false, nil
	}
}

var preInitCheckFunc = func() (bool, error) {
	// Run the service as a pre-init step.
	if os.Getenv(gocsi.EnvVarMode) == "mdm-info" {
		fmt.Fprintf(os.Stdout, "PowerFlex Container Storage Interface (CSI) Plugin starting in pre-init mode.")
		svc := service.NewPreInitService()
		err := svc.PreInit()
		return (err == nil), err
	}
	return false, nil
}

var driverRunFunc = func() error {
	run := driverRunLoopFunc
	if !*flags.enableLeaderElection {
		run(context.Background())
	} else {
		driverName := strings.Replace(service.Name, ".", "-", -1)
		lockName := fmt.Sprintf("driver-%s", driverName)
		err := k8sutils.CreateKubeClientSet()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "failed to create clientset for leader election: %v", err)
			return err
		}
		service.K8sClientset = k8sutils.Clientset
		// Attempt to become leader and start the driver
		err = k8sutils.LeaderElectionFunc(&k8sutils.Clientset, lockName, *flags.leaderElectionNamespace, run)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "failed to become leader: %v", err)
			return err
		}
	}
	return nil
}

var driverRunLoopFunc = func(ctx context.Context) {
	gocsi.Run(ctx, service.Name, "A PowerFlex Container Storage Interface (CSI) Plugin",
		usage, provider.New())
}

// sets environment variables
var setEnvsFunc = func() {
	// Always set X_CSI_DEBUG to false irrespective of what user has specified
	_ = os.Setenv(gocsi.EnvVarDebug, "false")
	// We always want to enable Request and Response logging(no reason for users to control this)
	_ = os.Setenv(gocsi.EnvVarReqLogging, "true")
	_ = os.Setenv(gocsi.EnvVarRepLogging, "true")
}

// initializes all driver flags
var initFlagsFunc = func() {
	flags.arrayConfigfile = flag.String("array-config", "", "yaml file with array(s) configuration")
	flags.driverConfigParamsfile = flag.String("driver-config-params", "", "yaml file with driver config params")
	flags.enableLeaderElection = flag.Bool("leader-election", false, "boolean to enable leader election")
	flags.leaderElectionNamespace = flag.String("leader-election-namespace", "", "namespace where leader election lease will be created")
	flags.kubeconfig = flag.String("kubeconfig", "", "absolute path to the kubeconfig file")
	flag.Parse()
}

// allows for override in UT to test codepaths that end in force-quit
var forceExit = func() {
	os.Exit(1)
}

const usage = `    X_CSI_VXFLEXOS_SDCGUID
        Specifies the GUID of the SDC. This is only used by the Node Service,
        and removes a need for calling an external binary to retrieve the GUID.
        If not set, the external binary will be invoked.

        The default value is empty.

    X_CSI_VXFLEXOS_THICKPROVISIONING
        Specifies whether thick provisiong should be used when creating volumes.

        The default value is false.

    X_CSI_VXFLEXOS_ENABLESNAPSHOTCGDELETE
        When a snapshot is deleted, if it is a member of a Consistency Group, enable automatic deletion
        of all snapshots in the consistency group.

        The default value is false.

    X_CSI_VXFLEXOS_ENABLELISTVOLUMESNAPSHOTS
        When listing volumes, if this option is is enabled, then volumes and snapshots will be returned.
        Otherwise only volumes are returned.

        The default value is false.

    X_CSI_METRICS_ENABLED
        Enable the shared Prometheus metrics HTTP endpoint on the driver pod.
        This is the master switch; gateway monitoring has no effect unless this is true.

        The default value is false.

    X_CSI_METRICS_PORT
        Port on which the Prometheus metrics endpoint is exposed.
        Accepts a bare port number ("9090") or a colon-prefixed address (":9090").

        The default value is 9090.

    X_CSI_METRICS_TLS_CERT_FILE
        Path to the PEM-encoded TLS certificate file for the metrics endpoint.
        When both X_CSI_METRICS_TLS_CERT_FILE and X_CSI_METRICS_TLS_KEY_FILE are
        set the endpoint is served over HTTPS instead of plain HTTP.

        The default value is empty (plain HTTP).

    X_CSI_METRICS_TLS_KEY_FILE
        Path to the PEM-encoded TLS private key file for the metrics endpoint.
        When both X_CSI_METRICS_TLS_CERT_FILE and X_CSI_METRICS_TLS_KEY_FILE are
        set the endpoint is served over HTTPS instead of plain HTTP.

        The default value is empty (plain HTTP).

    X_CSI_GATEWAY_MONITORING_ENABLED
        Enable PowerFlex Gateway health monitoring. Requires X_CSI_METRICS_ENABLED=true.
        When enabled, the controller pod polls each configured gateway and exposes
        availability metrics on the shared /metrics endpoint.

        The default value is false.

    X_CSI_GATEWAY_MONITORING_LEADER_ELECTION_ENABLED
        When true, only the controller that holds the gateway-monitor leader election
        lease runs the polling loop. All controllers still serve the /metrics endpoint.
        Recommended for multi-replica controller deployments to avoid duplicate polling.

        The default value is true (matches helm chart default).

    X_CSI_GATEWAY_MONITORING_POLL_INTERVAL
        How frequently the leader controller probes each gateway endpoint.
        Accepts a Go duration string (e.g. "30s", "1m"). Values below 5s are
        clamped to the default.

        The default value is 30s.
`
