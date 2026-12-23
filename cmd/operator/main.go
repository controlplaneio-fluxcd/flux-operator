// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"context"
	"crypto/fips140"
	"crypto/tls"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/polling"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/clusterreader"
	"github.com/fluxcd/cli-utils/pkg/kstatus/polling/engine"
	"github.com/fluxcd/pkg/apis/meta"
	"github.com/fluxcd/pkg/cache"
	runtimeCtrl "github.com/fluxcd/pkg/runtime/controller"
	"github.com/fluxcd/pkg/runtime/jitter"
	"github.com/fluxcd/pkg/runtime/leaderelection"
	"github.com/fluxcd/pkg/runtime/logger"
	"github.com/fluxcd/pkg/runtime/pprof"
	"github.com/fluxcd/pkg/runtime/probes"
	"github.com/fluxcd/pkg/spiffe"
	flag "github.com/spf13/pflag"
	"github.com/spiffe/go-spiffe/v2/exp/brokerapi"
	"github.com/spiffe/go-spiffe/v2/mtls"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcfg "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/builder"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/controller"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/entitlement"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/reporter"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web"
	webconfig "github.com/controlplaneio-fluxcd/flux-operator/internal/web/config"
	// +kubebuilder:scaffold:imports
)

const gracefulShutdownTimeout = 10 * time.Second

var (
	VERSION  = "0.0.0-dev.0"
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(fluxcdv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint: gocyclo
func main() {
	const (
		controllerName                              = "flux-operator"
		defaultServiceAccountEnvKey                 = "DEFAULT_SERVICE_ACCOUNT"
		defaultObjectIdentityServiceAccountEnvKey   = "DEFAULT_OBJECT_IDENTITY_SERVICE_ACCOUNT"
		defaultWorkloadIdentityServiceAccountEnvKey = "DEFAULT_WORKLOAD_IDENTITY_SERVICE_ACCOUNT" // legacy alias
		overrideManagersEnvKey                      = "OVERRIDE_MANAGERS"
		reportingIntervalEnvKey                     = "REPORTING_INTERVAL"
		runtimeNamespaceEnvKey                      = "RUNTIME_NAMESPACE"
		webServerPortEnvKey                         = "WEB_SERVER_PORT"
		webConfigSecretNameEnvKey                   = "WEB_CONFIG_SECRET_NAME"
		spiffeBrokerEndpointEnvKey                  = "SPIFFE_BROKER_ENDPOINT"
		spiffeBrokerIDsEnvKey                       = "SPIFFE_BROKER_IDS"
		authorizedWebUIClientsEnvKey                = "AUTHORIZED_WEB_UI_CLIENT_SPIFFE_IDS"
		watchConfigsLabelSelectorEnvKey             = "WATCH_CONFIGS_LABEL_SELECTOR"
		tokenCacheDefaultMaxSize                    = 100
		spiffeSourceTimeout                         = 30 * time.Second
	)

	var (
		concurrent                            int
		reportingInterval                     time.Duration
		requeueDependency                     time.Duration
		tokenCacheOptions                     cache.TokenFlags
		metricsAddr                           string
		healthAddr                            string
		leaderElectionOptions                 leaderelection.Options
		logOptions                            logger.Options
		rateLimiterOptions                    runtimeCtrl.RateLimiterOptions
		intervalJitterOptions                 jitter.IntervalOptions
		storagePath                           string
		defaultServiceAccount                 string
		defaultObjectIdentityServiceAccount   string
		defaultWorkloadIdentityServiceAccount string // legacy alias
		overrideFieldManagers                 []string
		watchOptions                          runtimeCtrl.WatchOptions
		webServerPort                         int
		webServerOnly                         bool
		webConfigFile                         string
		webConfigSecretName                   string
		spiffeBrokerEndpoint                  string
		spiffeBrokerIDs                       []string
		authorizedWebUIClients                []string
	)

	flag.IntVar(&concurrent, "concurrent", 10,
		"The number of concurrent resource reconciles.")
	flag.DurationVar(&reportingInterval, "reporting-interval", 5*time.Minute,
		"The interval at which the report is computed.")
	flag.DurationVar(&requeueDependency, "requeue-dependency", 5*time.Second,
		"The interval at which failing dependencies are reevaluated.")
	flag.StringVar(&metricsAddr, "metrics-addr", ":8080",
		"The address the metric endpoint binds to.")
	flag.StringVar(&healthAddr, "health-addr", ":8081",
		"The address the health endpoint binds to.")
	flag.StringVar(&storagePath, "storage-path", "/data",
		"The local storage path.")
	flag.StringVar(&defaultServiceAccount, "default-service-account", "",
		"Default service account used for impersonation.")
	flag.StringVar(&defaultObjectIdentityServiceAccount, "default-object-identity-service-account", "",
		"Default service account to use for object identity when not specified in resources.")
	flag.StringVar(&defaultWorkloadIdentityServiceAccount, "default-workload-identity-service-account", "",
		"Legacy alias for --default-object-identity-service-account.")
	flag.StringArrayVar(&overrideFieldManagers, "override-manager", []string{},
		"Field manager disallowed to perform changes on managed resources.")
	flag.CommandLine.StringVar(&watchOptions.ConfigsLabelSelector, "watch-configs-label-selector", meta.LabelKeyWatch+"="+meta.LabelValueWatchEnabled,
		"Watch for ConfigMaps and Secrets with matching labels.")
	flag.IntVar(&webServerPort, "web-server-port", 9080,
		"The port for the web server to listen on. If set to 0, the web server is disabled.")
	flag.BoolVar(&webServerOnly, "web-server-only", false,
		"Run only the web server without starting the controllers.")
	flag.StringVar(&webConfigFile, "web-config", "",
		"The path to the configuration file for the web server.")
	flag.StringVar(&webConfigSecretName, "web-config-secret-name", "",
		"The name of the Kubernetes Secret containing the web server configuration.")
	flag.StringVar(&spiffeBrokerEndpoint, spiffe.ControllerFlagSPIFFEBrokerEndpoint, "",
		"The SPIFFE Broker API endpoint.")
	flag.StringArrayVar(&spiffeBrokerIDs, spiffe.ControllerFlagSPIFFEBrokerID, []string{},
		"SPIFFE ID or prefix of the SPIFFE Broker API endpoint. Can be specified multiple times.")
	flag.StringArrayVar(&authorizedWebUIClients, "authorized-web-ui-client-spiffe-id", []string{},
		"SPIFFE ID or prefix of an authorized web UI client. Can be specified multiple times.")

	tokenCacheOptions.BindFlags(flag.CommandLine, tokenCacheDefaultMaxSize)
	logOptions.BindFlags(flag.CommandLine)
	rateLimiterOptions.BindFlags(flag.CommandLine)
	intervalJitterOptions.BindFlags(flag.CommandLine)
	leaderElectionOptions.BindFlags(flag.CommandLine)

	flag.Parse()

	// Enable leader election by default.
	if !flag.CommandLine.Changed("enable-leader-election") {
		leaderElectionOptions.Enable = true
	}

	logger.SetLogger(logger.NewLogger(logOptions))

	// Perform FIPS 140-3 check, will panic if integrity check fails.
	if fips140.Enabled() {
		setupLog.Info("Operating in FIPS 140-3 mode, integrity check passed")
	} else {
		setupLog.Error(errors.New("FIPS 140-3 mode disabled"), "Operating in non-FIPS mode is not supported")
		os.Exit(1)
	}

	runtimeNamespace := os.Getenv(runtimeNamespaceEnvKey)
	if runtimeNamespace == "" {
		runtimeNamespace = fluxcdv1.DefaultNamespace
		setupLog.Info("RUNTIME_NAMESPACE env var not set, defaulting to " + fluxcdv1.DefaultNamespace)
	}

	if err := intervalJitterOptions.SetGlobalJitter(nil); err != nil {
		setupLog.Error(err, "unable to set global jitter")
		os.Exit(1)
	}

	if v, ok := os.LookupEnv(watchConfigsLabelSelectorEnvKey); ok {
		watchOptions.ConfigsLabelSelector = v
	}

	watchConfigsPredicate, err := runtimeCtrl.GetWatchConfigsPredicate(watchOptions)
	if err != nil {
		setupLog.Error(err, "unable to configure watch configs label selector for controller")
		os.Exit(1)
	}

	// Allow the default service account names to be set by the environment variables.
	// Needed for the OLM Subscription that only allows env var configuration.
	if s := os.Getenv(defaultServiceAccountEnvKey); s != "" {
		defaultServiceAccount = s
	}

	// Resolve the default object identity ServiceAccount, preferring the new
	// flag and environment variable over their legacy aliases.
	objectIdentityFlagSet := flag.CommandLine.Changed("default-object-identity-service-account")
	workloadIdentityFlagSet := flag.CommandLine.Changed("default-workload-identity-service-account")
	objectIdentityEnv := os.Getenv(defaultObjectIdentityServiceAccountEnvKey)
	workloadIdentityEnv := os.Getenv(defaultWorkloadIdentityServiceAccountEnvKey)
	switch {
	case objectIdentityEnv != "":
		defaultObjectIdentityServiceAccount = objectIdentityEnv
	case objectIdentityFlagSet:
		// Keep the value set by the new flag.
	case workloadIdentityEnv != "":
		defaultObjectIdentityServiceAccount = workloadIdentityEnv
	case workloadIdentityFlagSet:
		defaultObjectIdentityServiceAccount = defaultWorkloadIdentityServiceAccount
	}
	if workloadIdentityFlagSet || workloadIdentityEnv != "" {
		setupLog.Info(builder.DefaultWorkloadIdentityServiceAccountLegacyWarning)
	}

	if s := os.Getenv(overrideManagersEnvKey); s != "" {
		overrideFieldManagers = strings.Split(s, ",")
	}
	if s := os.Getenv(spiffeBrokerEndpointEnvKey); s != "" {
		spiffeBrokerEndpoint = s
	}
	if s := os.Getenv(spiffeBrokerIDsEnvKey); s != "" {
		spiffeBrokerIDs = splitCommaSeparated(s)
	}
	if s := os.Getenv(authorizedWebUIClientsEnvKey); s != "" {
		authorizedWebUIClients = splitCommaSeparated(s)
	}

	// Allow the web server port to be set by an environment variable.
	if s := os.Getenv(webServerPortEnvKey); s != "" {
		port, err := strconv.Atoi(s)
		if err != nil {
			setupLog.Error(err, "unable to parse web server port", "value", s)
			os.Exit(1)
		}
		webServerPort = port
	}

	// Allow the reporting interval to be set by an environment variable.
	reportingIntervalEnv := os.Getenv(reportingIntervalEnvKey)
	if reportingIntervalEnv != "" {
		d, err := time.ParseDuration(reportingIntervalEnv)
		if err != nil {
			setupLog.Error(err, "unable to parse reporting interval", "value", reportingIntervalEnv)
			os.Exit(1)
		}
		reportingInterval = d
	}

	// Disable the status poller cache to reduce memory usage.
	clusterReader := engine.ClusterReaderFactoryFunc(clusterreader.NewDirectClusterReader)

	if webServerOnly {
		setupLog.Info("Starting in web server only mode, controllers are disabled")
		leaderElectionOptions.Enable = false
	} else {
		reporter.MustRegisterMetrics()
	}

	ctx := ctrl.SetupSignalHandler()

	// Initialize the SPIFFE Workload API client when the go-spiffe endpoint
	// is configured. The client is shared by the notifier, the web server and
	// the ResourceSetInputProvider controller.
	var spiffeSource *workloadapi.X509Source
	if os.Getenv(workloadapi.SocketEnv) != "" {
		sourceCtx, cancel := context.WithTimeout(ctx, spiffeSourceTimeout)
		source, err := workloadapi.NewX509Source(sourceCtx)
		cancel()
		if err != nil {
			setupLog.Error(err, "failed to initialize SPIFFE Workload API source")
			os.Exit(1)
		}
		spiffeSource = source
		defer func() {
			if err := spiffeSource.Close(); err != nil {
				setupLog.Error(err, "failed to close SPIFFE Workload API source")
			}
		}()
	}
	var spiffeTLSSource mtls.Source
	if spiffeSource != nil {
		spiffeTLSSource = spiffeSource
	}

	// Build the TLS configuration for the web UI when authorized client
	// identities are configured. Setting at least one client ID makes the
	// web server require SPIFFE mTLS from Ingress or Gateway proxies.
	var webUITLSConfig *tls.Config
	if len(authorizedWebUIClients) > 0 {
		if spiffeSource == nil {
			setupLog.Error(errors.New("authorized web UI clients require a SPIFFE Workload API source"),
				"invalid web UI SPIFFE configuration")
			os.Exit(1)
		}
		tlsConfig, err := spiffe.BuildTLSConfig(spiffeSource, authorizedWebUIClients...)
		if err != nil {
			setupLog.Error(err, "failed to initialize web UI SPIFFE TLS configuration")
			os.Exit(1)
		}
		webUITLSConfig = tlsConfig
	}

	// Initialize the SPIFFE Broker API client for the ResourceSetInputProvider
	// controller when the endpoint and IDs are configured. The web server in
	// standalone mode only needs the Workload API.
	var spiffeBroker *brokerapi.Client
	brokerEndpoint := spiffeBrokerEndpoint
	if brokerEndpoint == "" {
		brokerEndpoint = os.Getenv(brokerapi.SocketEnv)
	}
	if !webServerOnly && (brokerEndpoint != "" || len(spiffeBrokerIDs) > 0) {
		switch {
		case brokerEndpoint == "" || len(spiffeBrokerIDs) == 0:
			setupLog.Error(errors.New("SPIFFE Broker API endpoint and IDs must be set together"),
				"invalid SPIFFE Broker API configuration")
			os.Exit(1)
		case spiffeSource == nil:
			setupLog.Error(errors.New("SPIFFE Broker API requires a SPIFFE Workload API source"),
				"invalid SPIFFE Broker API configuration")
			os.Exit(1)
		default:
			var opts []brokerapi.ClientOption
			if brokerEndpoint != "" {
				opts = append(opts, brokerapi.WithAddr(brokerEndpoint))
			}
			brokerClient, err := spiffe.NewBrokerAPIClient(ctx, spiffeBrokerIDs, spiffeSource, opts...)
			if err != nil {
				setupLog.Error(err, "failed to initialize SPIFFE Broker API client")
				os.Exit(1)
			}
			spiffeBroker = brokerClient
			defer func() {
				if err := brokerClient.Close(); err != nil {
					setupLog.Error(err, "failed to close SPIFFE Broker API client")
				}
			}()
		}
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:   metricsAddr,
			ExtraHandlers: pprof.GetHandlers(),
		},
		HealthProbeBindAddress:        healthAddr,
		LeaderElection:                leaderElectionOptions.Enable,
		LeaderElectionID:              controllerName,
		LeaderElectionReleaseOnCancel: leaderElectionOptions.ReleaseOnCancel,
		LeaseDuration:                 &leaderElectionOptions.LeaseDuration,
		RenewDeadline:                 &leaderElectionOptions.RenewDeadline,
		RetryPeriod:                   &leaderElectionOptions.RetryPeriod,
		Controller: ctrlcfg.Controller{
			MaxConcurrentReconciles: concurrent,
			RecoverPanic:            new(true),
		},
		Client: ctrlclient.Options{
			Cache: &ctrlclient.CacheOptions{
				DisableFor: []ctrlclient.Object{&corev1.Secret{}, &corev1.ConfigMap{}},
			},
		},
		Cache: ctrlcache.Options{
			ByObject: map[ctrlclient.Object]ctrlcache.ByObject{
				&fluxcdv1.FluxInstance{}: {
					// Only the FluxInstance with the name 'flux' can be reconciled.
					Field: fields.SelectorFromSet(fields.Set{
						"metadata.name":      fluxcdv1.DefaultInstanceName,
						"metadata.namespace": runtimeNamespace,
					}),
				},
				&fluxcdv1.FluxReport{}: {
					// Only the FluxReport with the name 'flux' can be reconciled.
					Field: fields.SelectorFromSet(fields.Set{
						"metadata.name":      fluxcdv1.DefaultInstanceName,
						"metadata.namespace": runtimeNamespace,
					}),
				},
				// Pods are listed cluster-wide by the web server for the
				// controller metrics and the nodes snapshot.
				&corev1.Pod{}: {
					Transform: ctrlcache.TransformStripManagedFields(),
				},
				// Nodes are read in full only by the web server nodes snapshot
				// and readiness tracking, without the container images list.
				// The reporter lists them as metadata. The cache config is
				// per GVK, so the transform also applies to the metadata
				// Node informer, a separate PartialObjectMetadata key
				// would collide with this one.
				&corev1.Node{}: {
					Transform: web.TransformNode,
				},
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	if !webServerOnly {
		entitlementClient, err := entitlement.NewClient()
		if err != nil {
			setupLog.Error(err, "unable to create entitlement client")
			os.Exit(1)
		}

		var tokenCache *cache.TokenCache
		if tokenCacheOptions.MaxSize > 0 {
			tokenCache, err = cache.NewTokenCache(tokenCacheOptions.MaxSize,
				cache.WithMaxDuration(tokenCacheOptions.MaxDuration),
				cache.WithMetricsRegisterer(reporter.Registerer()),
				cache.WithMetricsPrefix("flux_token_"),
				cache.WithEventNamespaceLabel("exported_namespace"))
			if err != nil {
				setupLog.Error(err, "unable to create token cache")
				os.Exit(1)
			}
		}

		if err = (&controller.EntitlementReconciler{
			Client:            mgr.GetClient(),
			Scheme:            mgr.GetScheme(),
			StatusPoller:      polling.NewStatusPoller(mgr.GetClient(), mgr.GetRESTMapper(), polling.Options{}),
			StatusManager:     controllerName,
			EventRecorder:     mgr.GetEventRecorderFor(controllerName),
			WatchNamespace:    runtimeNamespace,
			EntitlementClient: entitlementClient,
		}).SetupWithManager(mgr,
			controller.EntitlementReconcilerOptions{
				RateLimiter: runtimeCtrl.GetRateLimiter(rateLimiterOptions),
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Entitlement")
			os.Exit(1)
		}

		if err = (&controller.FluxInstanceReconciler{
			Client:                mgr.GetClient(),
			APIReader:             mgr.GetAPIReader(),
			Scheme:                mgr.GetScheme(),
			ClusterReader:         clusterReader,
			SPIFFESource:          spiffeTLSSource,
			WebUIEnabled:          webServerPort > 0,
			StoragePath:           storagePath,
			StatusManager:         controllerName,
			OverrideFieldManagers: overrideFieldManagers,
			EventRecorder:         mgr.GetEventRecorderFor(controllerName),
		}).SetupWithManager(mgr,
			controller.FluxInstanceReconcilerOptions{
				RateLimiter: runtimeCtrl.GetRateLimiter(rateLimiterOptions),
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", fluxcdv1.FluxInstanceKind)
			os.Exit(1)
		}

		if err = (&controller.FluxInstanceArtifactReconciler{
			Client:        mgr.GetClient(),
			StatusManager: controllerName,
			EventRecorder: mgr.GetEventRecorderFor(controllerName),
		}).SetupWithManager(mgr,
			controller.FluxInstanceArtifactReconcilerOptions{
				RateLimiter: runtimeCtrl.GetRateLimiter(rateLimiterOptions),
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", fluxcdv1.FluxInstanceKind+"Artifact")
			os.Exit(1)
		}

		if err = (&controller.FluxReportReconciler{
			Client:            mgr.GetClient(),
			Scheme:            mgr.GetScheme(),
			StatusManager:     controllerName,
			EventRecorder:     mgr.GetEventRecorderFor(controllerName),
			WatchNamespace:    runtimeNamespace,
			ReportingInterval: reportingInterval,
			Version:           VERSION,
		}).SetupWithManager(mgr,
			controller.FluxReportReconcilerOptions{
				RateLimiter: runtimeCtrl.GetRateLimiter(rateLimiterOptions),
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", fluxcdv1.FluxReportKind)
			os.Exit(1)
		}

		if err = (&controller.ResourceSetReconciler{
			Client:                mgr.GetClient(),
			APIReader:             mgr.GetAPIReader(),
			Scheme:                mgr.GetScheme(),
			ClusterReader:         clusterReader,
			SPIFFESource:          spiffeTLSSource,
			StatusManager:         controllerName,
			EventRecorder:         mgr.GetEventRecorderFor(controllerName),
			DefaultServiceAccount: defaultServiceAccount,
			OverrideFieldManagers: overrideFieldManagers,
			RequeueDependency:     requeueDependency,
		}).SetupWithManager(ctx, mgr,
			controller.ResourceSetReconcilerOptions{
				RateLimiter:           runtimeCtrl.GetRateLimiter(rateLimiterOptions),
				WatchConfigsPredicate: watchConfigsPredicate,
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", fluxcdv1.ResourceSetKind)
			os.Exit(1)
		}

		if err = (&controller.ResourceSetInputProviderReconciler{
			Client:                              mgr.GetClient(),
			Scheme:                              mgr.GetScheme(),
			StatusManager:                       controllerName,
			EventRecorder:                       mgr.GetEventRecorderFor(controllerName),
			DefaultServiceAccount:               defaultServiceAccount,
			DefaultObjectIdentityServiceAccount: defaultObjectIdentityServiceAccount,
			SPIFFESource:                        spiffeTLSSource,
			SPIFFEBroker:                        spiffeBroker,
			TokenCache:                          tokenCache,
			Version:                             VERSION,
		}).SetupWithManager(mgr,
			controller.ResourceSetInputProviderReconcilerOptions{
				RateLimiter: runtimeCtrl.GetRateLimiter(rateLimiterOptions),
			}); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", fluxcdv1.ResourceSetInputProviderKind)
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	probes.SetupChecks(mgr, setupLog)

	// Start web server.
	if webServerPort > 0 {
		// Check web server configuration flags.
		if webConfigSecretName == "" {
			webConfigSecretName = os.Getenv(webConfigSecretNameEnvKey)
		}
		if webConfigSecretName != "" && webConfigFile != "" {
			err := errors.New("both web-config and web-config-secret-name are set, " +
				"only one of the two options can be used to configure the web server")
			setupLog.Error(err, "invalid web server configuration flags")
			os.Exit(1)
		}

		// Index Jobs by CronJob owner.
		if err := mgr.GetFieldIndexer().IndexField(ctx, &batchv1.Job{}, web.JobOwnerCronJobField, func(obj ctrlclient.Object) []string {
			job := obj.(*batchv1.Job)
			for _, ref := range job.OwnerReferences {
				if ref.APIVersion == "batch/v1" && ref.Kind == "CronJob" {
					return []string{ref.Name}
				}
			}
			return nil
		}); err != nil {
			setupLog.Error(err, "unable to create field index for Jobs by CronJob owner")
			os.Exit(1)
		}

		// Open configuration channel.
		var confChannel <-chan *fluxcdv1.WebConfigSpec
		var confWatcherStopped <-chan struct{}
		if webConfigSecretName != "" {
			confChannel, confWatcherStopped, err = webconfig.WatchSecret(
				ctx, webConfigSecretName, runtimeNamespace, mgr.GetConfig())
			if err != nil {
				setupLog.Error(err, "unable to watch web server configuration secret")
				os.Exit(1)
			}
		} else {
			conf, err := webconfig.Load(webConfigFile)
			if err != nil {
				setupLog.Error(err, "unable to load web server configuration file")
				os.Exit(1)
			}
			cch := make(chan *fluxcdv1.WebConfigSpec, 1)
			cch <- conf
			confChannel = cch

			if webConfigFile != "" {
				setupLog.Info("loaded web configuration from file", "file", webConfigFile)
			} else {
				setupLog.Info("no web configuration provided, will use defaults")
			}
		}

		webOpts := []web.ServerOption{
			web.WithSPIFFESource(spiffeTLSSource),
			web.WithWebUITLSConfig(webUITLSConfig),
		}

		// In web server only mode, report ready only after the web server
		// has applied its first configuration, as its API answers with 503
		// until then. When the controllers are running, the web server is
		// started only on the leader, so it must not gate the readiness.
		if webServerOnly {
			webReadyCheck := &web.ReadyCheck{}
			if err := mgr.AddReadyzCheck("web-server", webReadyCheck.Check); err != nil {
				setupLog.Error(err, "unable to create web server ready check")
				os.Exit(1)
			}
			webOpts = append(webOpts, web.WithReadyCheck(webReadyCheck))
		}

		// Fire off web server goroutine.
		webErr := make(chan error, 1)
		go func() {
			<-mgr.Elected()
			webErr <- web.RunServer(ctx,
				mgr,
				confChannel,
				VERSION,
				controllerName,
				runtimeNamespace,
				gracefulShutdownTimeout,
				webServerPort,
				webOpts...)
		}()

		// Defer graceful shutdown. Will run after the manager stops.
		defer func() {
			shutdownLog := ctrl.Log.WithName("shutdown")
			shutdownLog.Info("manager stopped, waiting for web server to stop")
			gracefulShutdownDeadline := time.After(gracefulShutdownTimeout)

			// Wait for the config watcher to stop.
			if confWatcherStopped != nil {
				select {
				case <-confWatcherStopped:
					shutdownLog.Info("web server configuration watcher gracefully stopped")
				case <-gracefulShutdownDeadline:
					shutdownLog.Info("timed out waiting for web server configuration watcher to stop")
					os.Exit(1)
				}
			}

			// Wait for the web server to stop.
			select {
			case err := <-webErr:
				if err != nil {
					shutdownLog.Error(err, "web server returned error")
					os.Exit(1)
				}
			case <-gracefulShutdownDeadline:
				shutdownLog.Info("timed out waiting for web server to stop")
				os.Exit(1)
			}

			shutdownLog.Info("web server gracefully stopped")
		}()
	}

	// Start the manager. This will block until the manager stops,
	// which happens when ctx is done.
	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}
}

// splitCommaSeparated splits a comma-separated list into non-empty,
// whitespace-trimmed values.
func splitCommaSeparated(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if v := strings.TrimSpace(part); v != "" {
			result = append(result, v)
		}
	}
	return result
}
