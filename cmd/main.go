/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"os"
	"runtime/debug"
	"time"

	// Sets GOMEMLIMIT to 0.9 x the container's cgroup memory limit at startup so
	// the GC collects aggressively before the kernel OOM-kills the pod. No-ops
	// safely when no cgroup memory limit is set.
	_ "github.com/KimMachineGun/automemlimit"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	monitoringv1 "github.com/devzero-inc/zxporter/api/v1"
	"github.com/devzero-inc/zxporter/internal/collector"
	"github.com/devzero-inc/zxporter/internal/controller"

	// +kubebuilder:scaffold:imports
	"github.com/devzero-inc/zxporter/internal/health"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(monitoringv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	// A local preview for users who opt in to sending ConfigMaps. It must come
	// before anything that needs a cluster.
	if len(os.Args) > 1 && os.Args[1] == collector.CustomConfigMapDryRunCommand {
		os.Exit(collector.RunCustomConfigMapDryRun(os.Args[2:], os.Stdout, os.Stderr))
	}

	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var reconcileInterval time.Duration
	var mpaServerPort int
	var pprofAddr string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(
		&metricsAddr,
		"metrics-bind-address",
		"0",
		"The address the metrics endpoint binds to. "+
			"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.",
	)
	flag.StringVar(
		&probeAddr,
		"health-probe-bind-address",
		":8081",
		"The address the probe endpoint binds to.",
	)
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(
		&secureMetrics,
		"metrics-secure",
		true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.",
	)
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.DurationVar(&reconcileInterval, "reconcile-interval", 5*time.Second,
		"The interval at which the controller will perform reconciliation.")
	flag.IntVar(&mpaServerPort, "mpa-server-port", 50051, "The port for the MPA gRPC server.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "127.0.0.1:8082",
		"The address the pprof endpoint binds to (serves /debug/pprof/*). "+
			"Defaults to localhost so it is only reachable via `kubectl port-forward`. "+
			"Set to empty to disable.")
	// Production logging: JSON at info. --zap-log-level and --zap-devel override it.
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// Read back the GOMEMLIMIT set by the automemlimit side-effect import above.
	// A value of math.MaxInt64 means no limit is in effect (e.g. no cgroup memory
	// limit); anything smaller confirms the GC ceiling is active.
	setupLog.Info("effective GOMEMLIMIT", "bytes", debug.SetMemoryLimit(-1))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: tlsOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.19.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// Initialize HealthManager and register components
	healthManager := health.NewHealthManager()
	healthManager.Register(health.ComponentCollectorManager)
	healthManager.Register(health.ComponentBufferQueue)
	healthManager.Register(health.ComponentDakrTransport)
	healthManager.Register(health.ComponentMpaServer)
	healthManager.Register(health.ComponentPrometheus)
	healthManager.Register(health.ComponentGPURuntimeResolver)
	healthManager.Register(health.ComponentClusterSizer)

	// Allow 2 minutes for the controller to win leader election and start
	// reconciling before enforcing readiness checks.
	healthManager.SuppressReadiness(2 * time.Minute)

	// When leader election is enabled, mark this pod as standby until it wins
	// the lease. Standby pods return 200 on /readyz so Kubernetes does not
	// repeatedly mark them unhealthy while they wait. The flag is cleared
	// (inside the goroutine below) the moment this pod is elected leader, at
	// which point the normal 2-minute readiness grace period takes over.
	if enableLeaderElection {
		healthManager.SetStandby(true)
	}

	// No need to add the standard controller with kubebuilder:scaffold:builder
	// The env-based controller doesn't rely on CRDs

	// New health server from health package
	healthServer := health.NewHealthServer(healthManager, probeAddr)
	if err := healthServer.Start(); err != nil {
		setupLog.Error(err, "unable to start health server")
		os.Exit(1)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := healthServer.Stop(ctx); err != nil {
			setupLog.Error(err, "error stopping health server")
		}
	}()

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: "", // Custom health server used instead
		PprofBindAddress:       pprofAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "055ced15.devzero.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = "devzero-system"
	}
	if err := mgr.Add(controller.NewGPURuntimeResolver(
		mgr.GetClient(), mgr.GetAPIReader(), namespace, 30*time.Second, healthManager,
	)); err != nil {
		setupLog.Error(err, "unable to add GPU runtime resolver")
		os.Exit(1)
	}
	if err := mgr.Add(controller.NewClusterSizer(
		mgr.GetClient(), mgr.GetAPIReader(), namespace, healthManager,
	)); err != nil {
		setupLog.Error(err, "unable to add cluster sizer")
		os.Exit(1)
	}

	// Setup the env-based controller instead of the standard controller
	envController, err := controller.NewEnvBasedController(mgr, healthManager, reconcileInterval, mpaServerPort)
	if err != nil {
		setupLog.Error(err, "unable to create environment-based controller")
		os.Exit(1)
	}

	// Add the controller to the manager
	err = mgr.Add(envController)
	if err != nil {
		setupLog.Error(err, "unable to add environment-based controller to manager")
		os.Exit(1)
	}

	ctx := ctrl.SetupSignalHandler()

	// Clear standby the moment this pod wins leader election so that normal
	// readiness checks (with the 2-minute grace period) take over.
	if enableLeaderElection {
		go func() {
			select {
			case <-mgr.Elected():
				healthManager.SetStandby(false)
			case <-ctx.Done():
			}
		}()
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
