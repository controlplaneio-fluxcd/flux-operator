// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fluxspiffe "github.com/fluxcd/pkg/spiffe"
	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web/auth"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web/kubeclient"
	"github.com/controlplaneio-fluxcd/flux-operator/web"
)

// Cannot be read from config.
const (
	serverTimeout = time.Minute
)

// TODO: Could be read from config.
const (
	reportInterval         = 20 * time.Second
	namespaceCacheDuration = reportInterval
)

var (
	errGracefulShutdownDeadlineExceeded = errors.New("graceful shutdown deadline exceeded")
	errServerNotConfigured              = errors.New("web server configuration not applied yet")
)

// ReadyCheck is a readiness check that passes once the web server
// has applied its first configuration. Until then, the web server
// serves the UI but answers API requests with 503.
type ReadyCheck struct {
	configured atomic.Bool
}

// Check returns an error until the web server has applied its first
// configuration. It satisfies the controller-runtime healthz.Checker type.
func (rc *ReadyCheck) Check(*http.Request) error {
	if !rc.configured.Load() {
		return errServerNotConfigured
	}
	return nil
}

// ServerOption configures the web server.
type ServerOption func(*serverOptions)

type serverOptions struct {
	spiffeSource fluxspiffe.TLSSource
	tlsConfig    *tls.Config
	readyCheck   *ReadyCheck
}

// WithSPIFFESource sets the SPIFFE Workload API source used by the web server.
func WithSPIFFESource(source fluxspiffe.TLSSource) ServerOption {
	return func(o *serverOptions) {
		o.spiffeSource = source
	}
}

// WithWebUITLSConfig sets the TLS configuration used by the web server.
func WithWebUITLSConfig(tlsConfig *tls.Config) ServerOption {
	return func(o *serverOptions) {
		o.tlsConfig = tlsConfig
	}
}

// WithReadyCheck sets the readiness check that the web server
// marks as passing after applying its first configuration.
func WithReadyCheck(readyCheck *ReadyCheck) ServerOption {
	return func(o *serverOptions) {
		o.readyCheck = readyCheck
	}
}

func newServerOptions(opts []ServerOption) serverOptions {
	var so serverOptions
	for _, opt := range opts {
		opt(&so)
	}
	return so
}

func handlerOptions(so serverOptions) []HandlerOption {
	if so.spiffeSource == nil {
		return nil
	}
	return []HandlerOption{withSPIFFESource(so.spiffeSource)}
}

func startWebServer(s *http.Server, tlsConfig *tls.Config, l logr.Logger) <-chan struct{} {
	serverStopped := make(chan struct{})
	go func() {
		defer close(serverStopped)
		l.Info("starting web server", "tls", tlsConfig != nil)
		var err error
		if tlsConfig != nil {
			err = s.ListenAndServeTLS("", "")
		} else {
			err = s.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			l.Error(err, "unable to start web server")
			os.Exit(1)
		}
	}()
	return serverStopped
}

// RunServer starts the web server and blocks
// until the provided context is canceled.
// Whenever a new configuration is received on the confChannel,
// it updates the server settings accordingly without downtime.
// The error returned is either from http.Server.Shutdown() or
// graceful shutdown deadline exceeded.
func RunServer(ctx context.Context, c cluster.Cluster,
	confChannel <-chan *fluxcdv1.WebConfigSpec,
	version, statusManager, namespace string,
	gracefulShutdownTimeout time.Duration, port int,
	opts ...ServerOption) error {

	so := newServerOptions(opts)
	l := ctrl.Log.WithName("web-server").WithValues("port", port)

	// Get event recorder.
	eventRecorder := c.GetEventRecorderFor("flux-operator-web-ui")

	// Build SPA handler.
	spaHandler := http.FileServer(http.FS(NewFileSystem(web.GetFS())))

	// Initialize HTTP handler with one that serves the SPA but 503 on API requests.
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.SetAnonymousAuthProviderCookie(w) // Always set auth-provider cookie.
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.Error(w, "server not initialized", http.StatusServiceUnavailable)
			return
		}
		spaHandler.ServeHTTP(w, r)
	})

	// Start server using the handler on a goroutine. Guard the handler
	// with a mutex so that it can be swapped on configuration updates.
	var handlerMu sync.RWMutex
	s := &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		ReadTimeout:  serverTimeout,
		WriteTimeout: serverTimeout,
		IdleTimeout:  serverTimeout,
		TLSConfig:    so.tlsConfig,

		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerMu.RLock()
			h := handler
			handlerMu.RUnlock()

			h.ServeHTTP(w, r)
		}),
	}
	serverStopped := startWebServer(s, so.tlsConfig, l)

	// Create management variables for the current handler.
	var cancelHandlerCtx context.CancelFunc
	var handlerStopped <-chan struct{}
	var closeAuth func(context.Context) error

	// Initialize them for the initial handler which does not fire off any goroutines.
	_, cancelHandlerCtx = context.WithCancel(context.Background())
	ch := make(chan struct{})
	close(ch)
	handlerStopped = ch
	closeAuth = func(context.Context) error { return nil }

	// Node Ready transitions tracker, registered once on the Node informer
	// so the history survives handler swaps. Flapping detection is skipped
	// when the informer can't be set up.
	nodeTransitions, err := StartReadyTransitionTracker(ctx, c.GetCache())
	if err != nil {
		l.Error(err, "node readiness flapping detection disabled, failed to watch nodes")
	}

	// Pod metrics collector state, preserved across configuration reloads
	// so the usage history survives handler swaps.
	var metricsCollector *MetricsCollector
	var metricsInterval time.Duration
	var cancelMetricsCtx context.CancelFunc
	var metricsStopped <-chan struct{}

	// Configure graceful shutdown procedure.
	gracefulShutdown := func() error {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), gracefulShutdownTimeout)
		defer cancelShutdown()

		// Shutdown the server.
		if err := s.Shutdown(shutdownCtx); err != nil {
			return err
		}
		select {
		case <-shutdownCtx.Done():
			return errGracefulShutdownDeadlineExceeded
		case <-serverStopped:
		}

		// Stop the auth provider background goroutines.
		if err := closeAuth(shutdownCtx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return errGracefulShutdownDeadlineExceeded
			}
			return err
		}

		// Wait for the current handler goroutines to stop.
		cancelHandlerCtx()
		select {
		case <-shutdownCtx.Done():
			return errGracefulShutdownDeadlineExceeded
		case <-handlerStopped:
		}

		// Stop the pod metrics collector.
		if metricsCollector != nil {
			cancelMetricsCtx()
			select {
			case <-shutdownCtx.Done():
				return errGracefulShutdownDeadlineExceeded
			case <-metricsStopped:
			}
		}
		return nil
	}

	// Listen for configuration updates.
	var conf *fluxcdv1.WebConfigSpec
	confVersion := "uninitialized"
	for {
		// If the context is done, initiate graceful shutdown.
		if ctx.Err() != nil {
			return gracefulShutdown()
		}

		// If there's no conf from the previous iteration, block until we get one.
		if conf == nil {
			select {
			case conf = <-confChannel:
			case <-ctx.Done(): // Context canceled while waiting for config, shutdown.
				return gracefulShutdown()
			}
		}

		// Log the configuration update.
		eventLog := l.WithValues("existingConfigVersion", confVersion, "newConfigVersion", conf.Version)
		eventLog.Info("web server configuration update received, will attempt to reconfigure the server")
		serverLog := l.WithValues("configVersion", conf.Version)

		// Create kubeclient.
		userCacheSize := 1 // Single cache entry if authentication is disabled or anonymous.
		if a := conf.Authentication; a != nil && a.Type != fluxcdv1.AuthenticationTypeAnonymous {
			userCacheSize = a.UserCacheSize
		}
		kubeClient, err := kubeclient.New(c.GetAPIReader(), c.GetClient(), c.GetConfig(), c.GetScheme(),
			userCacheSize, namespaceCacheDuration)
		if err != nil {
			eventLog.Error(err, "unable to create kubeclient with new configuration, keeping existing configuration")
			continue
		}

		// Create auth middleware.
		authMiddleware, newCloseAuth, err := auth.NewMiddleware(conf, kubeClient, serverLog)
		if err != nil {
			eventLog.Error(err, "unable to create auth middleware with new configuration, keeping existing configuration")
			continue
		}

		// Successfully created all components with the new configuration.
		confVersion = conf.Version

		// Reconcile the pod metrics collector with the new configuration.
		// The collector outlives handler swaps so the usage history is
		// preserved; it is only recreated when the metrics settings change.
		if metricsCollector != nil && (!conf.MetricsEnabled() || conf.MetricsScrapeInterval() != metricsInterval) {
			cancelMetricsCtx()
			<-metricsStopped
			metricsCollector = nil
		}
		if conf.MetricsEnabled() && metricsCollector == nil {
			lister, err := NewPodMetricsLister(c.GetConfig())
			if err != nil {
				serverLog.Error(err, "pod metrics collection disabled, failed to create metrics client")
			}
			nodeLister, nodeErr := NewNodeMetricsLister(c.GetConfig())
			if nodeErr != nil {
				serverLog.Error(nodeErr, "node metrics collection disabled, failed to create metrics client")
			}
			if err == nil {
				metricsInterval = conf.MetricsScrapeInterval()
				metricsCollector, cancelMetricsCtx, metricsStopped = startMetricsCollector(lister, nodeLister, metricsInterval, serverLog)
			}
		}

		// Create new handler.
		newHandlerCtx, cancelNewHandlerCtx := context.WithCancel(context.Background())
		newHandler, newHandlerStopped := NewHandler(newHandlerCtx, conf, spaHandler, kubeClient,
			metricsCollector, nodeTransitions, version, statusManager, namespace, reportInterval,
			eventRecorder, authMiddleware, serverLog, handlerOptions(so)...)

		conf = nil // Clear conf to receive a new one in the next iteration.

		// Route new requests to the new handler.
		handlerMu.Lock()
		handler = newHandler
		handlerMu.Unlock()
		if so.readyCheck != nil {
			so.readyCheck.configured.Store(true)
		}
		eventLog.Info("web server reconfiguration successful, new configuration was applied")

		// Swap handler management variables.
		cancelOldHandlerCtx, oldHandlerStopped, closeOldAuth := cancelHandlerCtx, handlerStopped, closeAuth
		cancelHandlerCtx, handlerStopped, closeAuth = cancelNewHandlerCtx, newHandlerStopped, newCloseAuth

		// Stop the old auth provider and handler, then wait for any of the possible events.
		closeOldAuthCtx, cancelCloseOldAuth := context.WithTimeout(context.Background(), 10*time.Second)
		if err := closeOldAuth(closeOldAuthCtx); err != nil {
			eventLog.Error(err, "failed to close old auth provider")
		}
		cancelCloseOldAuth()
		cancelOldHandlerCtx()
		select {
		case <-oldHandlerStopped:
			// Old handler stopped successfully, continue to the next iteration.
		case conf = <-confChannel:
			// Another configuration update received while waiting, let the next iteration handle it.
		case <-ctx.Done():
			// Context canceled, let the next iteration handle graceful shutdown.
		}
	}
}

// startMetricsCollector creates and starts a pod and node metrics collector
// on its own cancelable context. The node lister may be nil. Start performs
// the initial scrape synchronously so the first cached report can carry
// controller and node metrics.
func startMetricsCollector(lister PodMetricsLister, nodeLister NodeMetricsLister, interval time.Duration, l logr.Logger) (*MetricsCollector, context.CancelFunc, <-chan struct{}) {
	mc := NewMetricsCollector(lister, interval)
	mc.nodeLister = nodeLister
	ctx, cancel := context.WithCancel(context.Background())
	stopped := mc.Start(ctrl.LoggerInto(ctx, l))
	return mc, cancel, stopped
}

// processBatch processes at most maxItems with a fixed number of workers.
// At least one worker is always started, as a pool of none would never drain
// the work channel. Results preserve the input order regardless of worker
// completion order.
func processBatch[Item, Result any](items []Item, maxItems, workers int, process func(Item) Result) []Result {
	if len(items) > maxItems {
		items = items[:maxItems]
	}

	result := make([]Result, len(items))
	if len(items) == 0 {
		return result
	}

	if workers < 1 {
		workers = 1
	}

	work := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(items)) {
		wg.Go(func() {
			for i := range work {
				result[i] = process(items[i])
			}
		})
	}

	for i := range items {
		work <- i
	}
	close(work)
	wg.Wait()

	return result
}
