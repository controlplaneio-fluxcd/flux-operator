// Copyright 2025 Stefan Prodan.
// SPDX-License-Identifier: AGPL-3.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/k8s"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/skills"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/toolbox"
	"github.com/controlplaneio-fluxcd/flux-operator/cmd/mcp/toolbox/docindex"
)

var (
	VERSION = "0.0.0-dev.0"

	mcpImpl = &mcp.Implementation{
		Name:    "flux-operator-mcp",
		Version: VERSION,
	}
)

var rootCmd = &cobra.Command{
	Use:               "flux-operator-mcp",
	Version:           VERSION,
	SilenceUsage:      true,
	SilenceErrors:     true,
	DisableAutoGenTag: true,
	Long: `Model Context Protocol Server for interacting with Flux Operator.
⚠️ Please note that this MCP server is in preview and under development.
While we try our best not to introduce breaking changes, they may occur when
we adapt to new features and/or find better ways to facilitate what it does.`,
}

type rootFlags struct {
	timeout         time.Duration
	maskSecrets     bool
	readOnly        bool
	transport       string
	port            int
	addr            string
	toolCallLogFile string
}

var (
	rootArgs = rootFlags{
		timeout: time.Minute,
	}
	kubeconfigArgs = genericclioptions.NewConfigFlags(false)
)

func init() {
	rootCmd.PersistentFlags().DurationVar(&rootArgs.timeout, "timeout", rootArgs.timeout,
		"The length of time to wait before giving up on the current operation.")
	rootCmd.PersistentFlags().BoolVar(&rootArgs.maskSecrets, "mask-secrets", true,
		"Mask secrets in the MCP server output")
	rootCmd.PersistentFlags().BoolVar(&rootArgs.readOnly, "read-only", false,
		"Run the MCP server in read-only mode, disabling write and delete operations.")
	rootCmd.PersistentFlags().StringVar(&rootArgs.transport, "transport", "stdio",
		"The transport protocol to use for the MCP server. Options: [stdio, http].")
	rootCmd.PersistentFlags().IntVar(&rootArgs.port, "port", 8080,
		"The port to use for the MCP server. This is only used when the transport is not 'stdio'.")
	rootCmd.PersistentFlags().StringVar(&rootArgs.addr, "addr", "",
		"The address to bind the MCP server to. This is only used when the transport is not 'stdio'. It cannot contain a port (use --port instead).")
	rootCmd.PersistentFlags().StringVar(&rootArgs.toolCallLogFile, "tool-call-log-file", "",
		"Path to a JSONL file for appending MCP tool call inputs and outputs.")
	addKubeConfigFlags(rootCmd)
	rootCmd.SetOut(os.Stdout)
	rootCmd.AddCommand(serveCmd)
}

func main() {
	ctrllog.SetLogger(logr.New(ctrllog.NullLogSink{}))

	if err := rootCmd.Execute(); err != nil {
		rootCmd.PrintErrf("✗ %v\n", err)
		os.Exit(1)
	}
}

// addKubeConfigFlags maps the kubectl config flags to the given persistent flags.
// The default namespace is set to the value found in current kubeconfig context.
func addKubeConfigFlags(cmd *cobra.Command) {
	namespace := "default"
	// Try to read the default namespace from the current context.
	if ns, _, err := kubeconfigArgs.ToRawKubeConfigLoader().Namespace(); err == nil {
		namespace = ns
	}
	kubeconfigArgs.Namespace = &namespace

	cmd.PersistentFlags().StringVar(kubeconfigArgs.KubeConfig, "kubeconfig", getCurrentKubeconfigPath(),
		"Path to the kubeconfig file.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.Context, "kube-context", "",
		"The name of the kubeconfig context to use.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.Impersonate, "kube-as", "",
		"Username to impersonate for the operation. User could be a regular user or a service account in a namespace.")
	cmd.PersistentFlags().StringArrayVar(kubeconfigArgs.ImpersonateGroup, "kube-as-group", nil,
		"Group to impersonate for the operation, this flag can be repeated to specify multiple groups.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.ImpersonateUID, "kube-as-uid", "",
		"UID to impersonate for the operation.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.BearerToken, "kube-token", "",
		"Bearer token for authentication to the API server.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.APIServer, "kube-server", "",
		"The address and port of the Kubernetes API server.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.TLSServerName, "kube-tls-server-name", "",
		"Server name to use for server certificate validation. If it is not provided, the hostname used to contact the server is used.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.CertFile, "kube-client-certificate", "",
		"Path to a client certificate file for TLS.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.KeyFile, "kube-client-key", "",
		"Path to a client key file for TLS.")
	cmd.PersistentFlags().StringVar(kubeconfigArgs.CAFile, "kube-certificate-authority", "",
		"Path to a cert file for the certificate authority.")
	cmd.PersistentFlags().BoolVar(kubeconfigArgs.Insecure, "kube-insecure-skip-tls-verify", false,
		"if true, the Kubernetes API server's certificate will not be checked for validity. This will make your HTTPS connections insecure.")
	cmd.PersistentFlags().StringVarP(kubeconfigArgs.Namespace, "namespace", "n",
		*kubeconfigArgs.Namespace, "The the namespace scope for the operation.")
}

func getCurrentKubeconfigPath() string {
	defaultPath := ""

	kubeConfig := os.Getenv("KUBECONFIG")
	if kubeConfig == "" {
		return defaultPath
	}

	paths := filepath.SplitList(kubeConfig)
	if len(paths) == 1 {
		return paths[0]
	}

	var currentContext string
	for _, path := range paths {
		conf, err := clientcmd.LoadFromFile(path)
		if err != nil {
			continue
		}
		if currentContext == "" {
			currentContext = conf.CurrentContext
		}
		_, ok := conf.Contexts[currentContext]
		if ok {
			return path
		}
	}
	return defaultPath
}

// newHTTPHandler returns the HTTP handler serving the MCP server
// over the Streamable HTTP transport at the /mcp path.
// The server runs in stateless mode as required by the MCP specification
// 2026-07-28: session IDs are ignored and no per-client state is kept,
// so the server can be scaled horizontally without sticky sessions.
// Clients using older protocol versions negotiate down automatically.
func newHTTPHandler(mcpServer *mcp.Server) http.Handler {
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{
			Stateless: true,
			// Cancel the tool handler context when the client aborts the
			// HTTP request, so abandoned calls don't keep running.
			PropagateRequestCancellation: true,
		},
	)
	mux := http.NewServeMux()
	mux.Handle("/mcp", handler)
	return mux
}

// newMCPServer returns the MCP server with the tools of the manager
// and the skills of the catalog registered.
func newMCPServer(tm *toolbox.Manager, catalog *skills.Catalog, inCluster bool) (*mcp.Server, []string, error) {
	caps := &mcp.ServerCapabilities{
		Tools: &mcp.ToolCapabilities{},
	}
	skills.AddCapabilities(caps)
	mcpServer := mcp.NewServer(mcpImpl, &mcp.ServerOptions{
		Instructions: tm.Instructions(inCluster) + "\n\n" + catalog.Instructions(),
		Capabilities: caps,
	})
	if err := catalog.Register(mcpServer); err != nil {
		return nil, nil, fmt.Errorf("failed to register agent skills: %w", err)
	}
	registered := tm.RegisterTools(mcpServer, inCluster)
	return mcpServer, registered, nil
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the MCP server",
	RunE:  serveCmdRun,
}

func serveCmdRun(cmd *cobra.Command, args []string) error {
	inCluster := os.Getenv("KUBERNETES_SERVICE_HOST") != ""
	if inCluster {
		log.Printf("Starting the MCP server in-cluster with read-only mode set to %t", rootArgs.readOnly)
	}

	if os.Getenv("KUBECONFIG") == "" && !inCluster {
		return errors.New("KUBECONFIG environment variable is not set")
	}

	if err := docindex.Load(); err != nil {
		return fmt.Errorf("failed to load Flux documentation search index: %w", err)
	}

	skillCatalog, err := skills.LoadEmbedded()
	if err != nil {
		return fmt.Errorf("failed to load Flux agent skills: %w", err)
	}

	// Create the MCP server with instructions tailored to the enabled tools and skills
	kubeClient := k8s.NewClientFactory(kubeconfigArgs)
	tm := toolbox.NewManager(kubeClient, rootArgs.timeout, rootArgs.maskSecrets, rootArgs.readOnly,
		rootArgs.transport == "stdio" && !inCluster)
	mcpServer, _, err := newMCPServer(tm, skillCatalog, inCluster)
	if err != nil {
		return err
	}
	if rootArgs.toolCallLogFile != "" {
		mcpServer.AddReceivingMiddleware(toolCallLogMiddleware(rootArgs.toolCallLogFile))
	}

	// Start server based on transport type
	var mcpHandler http.Handler
	ctx := ctrl.SetupSignalHandler()

	switch rootArgs.transport {
	case "stdio":
		if err := mcpServer.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("failed to run MCP server over stdio: %w", err)
		}
		return nil
	case "http":
		mcpHandler = newHTTPHandler(mcpServer)
	case "sse":
		return errors.New("the 'sse' transport has been removed, use the 'http' transport instead")
	default:
		return fmt.Errorf("unknown transport: '%s'", rootArgs.transport)
	}

	// If the code reaches here, we have an HTTP server to start.

	// MCP spec says local servers should bind to localhost:
	// https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http#security-&-endpoint
	if rootArgs.addr == "" && !inCluster {
		rootArgs.addr = "127.0.0.1"
	}
	addr := fmt.Sprintf("%s:%d", rootArgs.addr, rootArgs.port)

	httpServer := &http.Server{
		Addr:    addr,
		Handler: mcpHandler,
	}
	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Failed to start HTTP server: %v", err)
		}
	}()
	<-ctx.Done()
	log.Println("Shutting down HTTP server...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("Failed to shutdown HTTP server: %v", err)
	}
	log.Println("HTTP server stopped.")
	return nil
}
