// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package web

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	fluxcdv1 "github.com/controlplaneio-fluxcd/flux-operator/api/v1"
	"github.com/controlplaneio-fluxcd/flux-operator/internal/web/config"
)

func TestRunServer_ConfigWatcher(t *testing.T) {
	g := NewWithT(t)

	// Create a cancellable context for the server.
	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()

	// Create the test namespace for the config secret.
	testNamespace := "test-server-config-ns"
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: testNamespace,
		},
	}
	g.Expect(testClient.Create(ctx, ns)).To(Succeed())
	defer testClient.Delete(ctx, ns)

	// Create the initial config secret without authentication configured.
	secretName := "test-web-config"
	initialConfigYAML := `apiVersion: web.fluxcd.controlplane.io/v1
kind: Config
spec: {}
`
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: testNamespace,
		},
		Data: map[string][]byte{
			"config.yaml": []byte(initialConfigYAML),
		},
	}
	g.Expect(testClient.Create(ctx, secret)).To(Succeed())
	defer testClient.Delete(ctx, secret)

	// Inject a logger into the context for the watcher.
	l := logr.Discard()
	watcherCtx := log.IntoContext(serverCtx, l)

	// Start watching the config secret.
	confChannel, confWatcherStopped, err := config.WatchSecret(
		watcherCtx, secretName, testNamespace, testEnv.Config)
	g.Expect(err).NotTo(HaveOccurred())

	// Create a listener on a random port to get an available port.
	lis, err := net.Listen("tcp", ":0")
	g.Expect(err).NotTo(HaveOccurred())
	addr := lis.Addr().(*net.TCPAddr)
	port := fmt.Sprintf("%d", addr.Port)
	// Close the listener so the server can bind to this port.
	g.Expect(lis.Close()).To(Succeed())

	// Start the server in a goroutine.
	serverErrCh := make(chan error, 1)
	go func() {
		serverErrCh <- RunServer(serverCtx,
			testCluster,
			confChannel,
			"test-version",
			"test-status-manager",
			testNamespace,
			10*time.Second,
			addr.Port)
	}()

	// Wait for the server to start.
	g.Eventually(func() error {
		_, err := http.Get("http://localhost:" + port + "/")
		return err
	}, 5*time.Second, 100*time.Millisecond).Should(Succeed())

	// Make an HTTP call to /oauth2/authorize - should return 200
	// (serving index page) because OAuth2 is not configured.
	// The "/" handler is a catch-all that serves index.html.
	resp, err := http.Get("http://localhost:" + port + "/oauth2/authorize")
	g.Expect(err).NotTo(HaveOccurred())
	_ = resp.Body.Close()
	g.Expect(resp.StatusCode).To(Equal(http.StatusOK),
		"should return 200 (index page) when OAuth2 is not configured")

	// Update the secret with OAuth2 configuration.
	oauth2ConfigYAML := `apiVersion: web.fluxcd.controlplane.io/v1
kind: Config
spec:
  baseURL: http://localhost:` + port + `
  authentication:
    type: OAuth2
    oauth2:
      provider: OIDC
      clientID: flux-operator-web
      clientSecret: flux-ui-secret
      issuerURL: https://auth.example.com
`
	secret.Data["config.yaml"] = []byte(oauth2ConfigYAML)
	g.Expect(testClient.Update(ctx, secret)).To(Succeed())

	// Wait for the server to reconfigure and return 303 on /oauth2/authorize.
	// We need to use a custom HTTP client that does not follow redirects.
	httpClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	g.Eventually(func() int {
		resp, err := httpClient.Get("http://localhost:" + port + "/oauth2/authorize")
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}, 30*time.Second, 500*time.Millisecond).Should(Equal(http.StatusSeeOther),
		"should return 303 redirect when OAuth2 is configured")

	// Now switch back to no authentication and verify.
	secret.Data["config.yaml"] = []byte(initialConfigYAML)
	g.Expect(testClient.Update(ctx, secret)).To(Succeed())
	g.Eventually(func() int {
		resp, err := http.Get("http://localhost:" + port + "/oauth2/authorize")
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}, 30*time.Second, 500*time.Millisecond).Should(Equal(http.StatusOK),
		"should return 200 (index page) when OAuth2 is removed from config")

	// Shutdown the server.
	cancelServer()

	// Wait for server to stop gracefully.
	gracefulShutdownDeadline := time.After(10 * time.Second)
	select {
	case <-confWatcherStopped:
		select {
		case err := <-serverErrCh:
			g.Expect(err).NotTo(HaveOccurred())
		case <-gracefulShutdownDeadline:
			t.Fatal("timed out waiting for web server to stop")
		}
	case <-gracefulShutdownDeadline:
		t.Fatal("timed out waiting for web server configuration watcher to stop")
	}
}

func TestRunServer_ReadyCheck(t *testing.T) {
	g := NewWithT(t)

	// Create a cancellable context for the server.
	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()

	// Create a listener on a random port to get an available port.
	lis, err := net.Listen("tcp", ":0")
	g.Expect(err).NotTo(HaveOccurred())
	addr := lis.Addr().(*net.TCPAddr)
	port := fmt.Sprintf("%d", addr.Port)
	// Close the listener so the server can bind to this port.
	g.Expect(lis.Close()).To(Succeed())

	// Start the server without sending a configuration.
	readyCheck := &ReadyCheck{}
	confChannel := make(chan *fluxcdv1.WebConfigSpec, 1)
	serverErrCh := make(chan error, 1)
	go func() {
		serverErrCh <- RunServer(serverCtx,
			testCluster,
			confChannel,
			"test-version",
			"test-status-manager",
			"default",
			10*time.Second,
			addr.Port,
			WithReadyCheck(readyCheck))
	}()

	// getAPI returns the status code and body of an API request.
	getAPI := func() (int, string) {
		resp, err := http.Get("http://localhost:" + port + "/api/v1/report")
		if err != nil {
			return 0, ""
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body)
	}

	// Wait for the server to start, the API is not initialized yet
	// and the ready check must fail.
	g.Eventually(func() int {
		code, _ := getAPI()
		return code
	}, 5*time.Second, 100*time.Millisecond).Should(Equal(http.StatusServiceUnavailable))
	g.Expect(readyCheck.Check(nil)).To(MatchError(errServerNotConfigured))

	// Send the default configuration and wait for the ready check to pass.
	conf, err := config.Load("")
	g.Expect(err).NotTo(HaveOccurred())
	confChannel <- conf
	g.Eventually(func() error {
		return readyCheck.Check(nil)
	}, 30*time.Second, 100*time.Millisecond).Should(Succeed())

	// The API must be served by the configured handler.
	_, body := getAPI()
	g.Expect(body).NotTo(ContainSubstring("server not initialized"))

	// Shutdown the server.
	cancelServer()
	select {
	case err := <-serverErrCh:
		g.Expect(err).NotTo(HaveOccurred())
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for web server to stop")
	}
}

func TestProcessBatchBoundsConcurrencyAndPreservesOrder(t *testing.T) {
	g := NewWithT(t)
	items := []int{0, 1, 2, 3, 4, 5, 6, 7}
	started := make(chan struct{}, len(items))
	release := make(chan struct{})
	done := make(chan []int, 1)

	go func() {
		done <- processBatch(items, 6, 4, func(item int) int {
			started <- struct{}{}
			<-release
			return item * 10
		})
	}()

	for range 4 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("timed out waiting for the four workers to start")
		}
	}

	select {
	case <-started:
		close(release)
		t.Fatal("more than four items were processed concurrently")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)

	select {
	case result := <-done:
		g.Expect(result).To(Equal([]int{0, 10, 20, 30, 40, 50}))
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for batch processing to finish")
	}
}

func TestProcessBatchStartsAtLeastOneWorker(t *testing.T) {
	g := NewWithT(t)
	done := make(chan []int, 1)

	go func() {
		done <- processBatch([]int{1, 2, 3}, 3, 0, func(item int) int {
			return item * 10
		})
	}()

	select {
	case result := <-done:
		g.Expect(result).To(Equal([]int{10, 20, 30}))
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for batch processing with a worker count below one")
	}
}
