/*
MIT License

Copyright (c) 2024 Infisical

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	secretsv1alpha1 "github.com/Infisical/infisical/k8-operator/api/v1alpha1"
	secretsv1beta1 "github.com/Infisical/infisical/k8-operator/api/v1beta1"
	"github.com/Infisical/infisical/k8-operator/internal/auth"
	inmemoryCache "github.com/Infisical/infisical/k8-operator/internal/cache"
	"github.com/Infisical/infisical/k8-operator/internal/config"
	"github.com/Infisical/infisical/k8-operator/internal/controller"
	controllerv1beta1 "github.com/Infisical/infisical/k8-operator/internal/controller/v1beta1"
	infisicalmetrics "github.com/Infisical/infisical/k8-operator/internal/metrics"
	"github.com/Infisical/infisical/k8-operator/internal/template"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(secretsv1alpha1.AddToScheme(scheme))

	utilruntime.Must(secretsv1beta1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var namespaces string
	var deprecatedScopedNamespaceWarning bool
	var maxConcurrency int
	var namespaceIsolation bool
	var gcpWorkloadIdentityPool string
	var gcpWorkloadIdentityProvider string

	var tlsOpts []func(*tls.Config)
	flag.IntVar(&maxConcurrency, "max-concurrency", 1,
		"Max concurrent reconciles for each of InfisicalStaticSecret and InfisicalStaticSecretPush. Must be at least 1.")
	flag.StringVar(&namespaces, "namespaces", "", "Comma-separated list of namespaces to watch. If empty, watches all namespaces (cluster-scoped)")
	flag.BoolVar(&namespaceIsolation, "namespace-isolation", false,
		"If set, v1beta1 resources can only reference objects in their own namespace, including the default InfisicalAuth "+
			"and InfisicalConnection. v1alpha1 resources aren't restricted.")
	flag.StringVar(&gcpWorkloadIdentityPool, "gcp-workload-identity-pool", "",
		"The cluster's GCP workload identity pool, such as <project>.svc.id.goog, for GCP ID Token Auth with a service account. "+
			"Set it with --gcp-workload-identity-provider. If empty, it's read from the cluster's fleet membership, or from the GKE metadata server.")
	flag.StringVar(&gcpWorkloadIdentityProvider, "gcp-workload-identity-provider", "",
		"The cluster's GCP workload identity provider, such as https://gkehub.googleapis.com/projects/<project>/locations/global/memberships/<membership>. "+
			"Set it with --gcp-workload-identity-pool. If empty, it's read from the cluster's fleet membership, or from the GKE metadata server.")
	flag.BoolVar(&deprecatedScopedNamespaceWarning, "deprecated-scoped-namespace-warning", false, "If true, logs a deprecation warning for the scopedNamespace field")
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	// Resolve the SDK log writer once at startup from INFISICAL_LOG_WRITER
	// (set by the Helm chart from .Values.logging.writer). Unset/empty
	// defaults to stderr; invalid values fail fast.
	logWriter := config.GetDefaultLogWriter()
	config.API_LOG_WRITER = logWriter.Writer()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts), zap.WriteTo(config.API_LOG_WRITER)))

	if maxConcurrency < 1 {
		setupLog.Error(fmt.Errorf("must be at least 1, got %d", maxConcurrency), "invalid --max-concurrency")
		os.Exit(1)
	}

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

	// Create watchers for metrics and webhooks certificates
	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "Failed to initialize webhook certificate watcher")
			os.Exit(1)
		}

		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{
		TLSOpts: webhookTLSOpts,
	})

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	// if secureMetrics {
	// FilterProvider is used to protect the metrics endpoint with authn/authz.
	// These configurations ensure that only authorized users and service accounts
	// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
	// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
	// metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	// }

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "to initialize metrics certificate watcher", "error", err)
			os.Exit(1)
		}

		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	managerOptions := ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "cf2b8c44.infisical.com",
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
	}

	// Parse namespaces and configure cache for namespace-scoped watching
	var namespaceList []string
	if namespaces != "" {
		for _, ns := range strings.Split(namespaces, ",") {
			ns = strings.TrimSpace(ns)
			if ns != "" {
				namespaceList = append(namespaceList, ns)
			}
		}
	}

	isNamespaceScoped := len(namespaceList) > 0

	// Log deprecation warning if using the deprecated scopedNamespace field
	if deprecatedScopedNamespaceWarning {
		setupLog.Info("WARNING: The 'scopedNamespace' field is deprecated and will be removed in a future version. Please use 'scopedNamespaces' (plural) instead.")
	}

	// Only set cache options if we're namespace-scoped
	if isNamespaceScoped {
		defaultNamespaces := make(map[string]cache.Config)
		for _, ns := range namespaceList {
			defaultNamespaces[ns] = cache.Config{}
		}
		managerOptions.Cache = cache.Options{
			Scheme:            scheme,
			DefaultNamespaces: defaultNamespaces,
		}
		ctrl.Log.Info(fmt.Sprintf("Watching CRDs in namespaces: %v", namespaceList))
	}

	config.NAMESPACE_ISOLATION = namespaceIsolation
	if namespaceIsolation {
		setupLog.Info("Namespace isolation is enabled: v1beta1 resources can only reference objects in their own namespace")
	}

	if (gcpWorkloadIdentityPool == "") != (gcpWorkloadIdentityProvider == "") {
		setupLog.Error(nil, "--gcp-workload-identity-pool and --gcp-workload-identity-provider must be set together")
		os.Exit(1)
	}
	config.GCP_WORKLOAD_IDENTITY_POOL = gcpWorkloadIdentityPool
	config.GCP_WORKLOAD_IDENTITY_PROVIDER = gcpWorkloadIdentityProvider

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), managerOptions)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	authCache, err := inmemoryCache.NewAuthCache(
		// If token TTL is less than 10 seconds, we ignore it don't
		// persist it on the cache
		inmemoryCache.WithMinTTLThreshold(10 * time.Second),
	)
	if err != nil {
		setupLog.Error(err, "unable to start auth cache")
		os.Exit(1)
	}
	defer authCache.Cleanup()

	projectIDCache, err := inmemoryCache.NewResourceCache[string](30 * time.Minute)
	if err != nil {
		setupLog.Error(err, "unable to start resource cache")
		os.Exit(1)
	}
	defer projectIDCache.Cleanup()

	authStrategyResolver := auth.NewAuthStrategyResolver(mgr.GetClient(), authCache, ctrl.Log, isNamespaceScoped)

	template.InitializeTemplateFunctions()

	if err := (&controller.InfisicalSecretReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		BaseLogger:        ctrl.Log,
		IsNamespaceScoped: isNamespaceScoped,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalSecret")
		os.Exit(1)
	}
	if err := (&controller.InfisicalPushSecretReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		IsNamespaceScoped: isNamespaceScoped,
		BaseLogger:        ctrl.Log,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalPushSecret")
		os.Exit(1)
	}
	if err := (&controller.InfisicalDynamicSecretReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		BaseLogger:        ctrl.Log,
		IsNamespaceScoped: isNamespaceScoped,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalDynamicSecret")
		os.Exit(1)
	}
	if err := (&controllerv1beta1.InfisicalConnectionReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		BaseLogger:        ctrl.Log,
		IsNamespaceScoped: isNamespaceScoped,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalConnection")
		os.Exit(1)
	}
	if err := (&controllerv1beta1.InfisicalAuthReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		BaseLogger:        ctrl.Log,
		IsNamespaceScoped: isNamespaceScoped,
		AuthResolver:      authStrategyResolver,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalAuth")
		os.Exit(1)
	}
	if err := (&controllerv1beta1.InfisicalStaticSecretReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		BaseLogger:              ctrl.Log,
		IsNamespaceScoped:       isNamespaceScoped,
		AuthResolver:            authStrategyResolver,
		ProjectIDCache:          projectIDCache,
		MaxConcurrentReconciles: maxConcurrency,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalStaticSecret")
		os.Exit(1)
	}
	if err := (&controllerv1beta1.InfisicalStaticSecretPushReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		BaseLogger:              ctrl.Log,
		IsNamespaceScoped:       isNamespaceScoped,
		AuthResolver:            authStrategyResolver,
		ProjectIDCache:          projectIDCache,
		MaxConcurrentReconciles: maxConcurrency,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "InfisicalStaticSecretPush")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := ctrlmetrics.Registry.Register(infisicalmetrics.NewStaticSecretCollector(mgr.GetClient())); err != nil {
		setupLog.Error(err, "unable to register InfisicalStaticSecret metrics")
		os.Exit(1)
	}

	if metricsCertWatcher != nil {
		setupLog.Info("Adding metrics certificate watcher to manager")
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "unable to add metrics certificate watcher to manager")
			os.Exit(1)
		}
	}

	if webhookCertWatcher != nil {
		setupLog.Info("Adding webhook certificate watcher to manager")
		if err := mgr.Add(webhookCertWatcher); err != nil {
			setupLog.Error(err, "unable to add webhook certificate watcher to manager")
			os.Exit(1)
		}
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
