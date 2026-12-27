// Package main implements the DB MCP Server, a multi-database server providing
// AI assistants with structured access to multiple database systems through
// the Model Context Protocol (MCP).
package main

// TODO: Refactor main.go to separate server initialization logic from configuration loading
// TODO: Create dedicated server setup package for better separation of concerns
// TODO: Implement structured logging instead of using standard log package
// TODO: Consider using a configuration management library like Viper for better config handling

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/FreePeak/cortex/pkg/server"

	"github.com/FreePeak/db-mcp-server/internal/config"
	"github.com/FreePeak/db-mcp-server/internal/delivery/mcp"
	"github.com/FreePeak/db-mcp-server/internal/logger"
	"github.com/FreePeak/db-mcp-server/internal/repository"
	"github.com/FreePeak/db-mcp-server/internal/usecase"
	"github.com/FreePeak/db-mcp-server/pkg/dbtools"
	pkgLogger "github.com/FreePeak/db-mcp-server/pkg/logger"
)

// findConfigFile attempts to find config.json in the current directory or parent directories
func findConfigFile() string {
	// Default config file name
	const defaultConfigFile = "config.json"

	// Check if the file exists in current directory
	if _, err := os.Stat(defaultConfigFile); err == nil {
		return defaultConfigFile
	}

	// Get current working directory
	cwd, err := os.Getwd()
	if err != nil {
		logger.Error("Error getting current directory: %v", err)
		return defaultConfigFile
	}

	// Try up to 3 parent directories
	for i := 0; i < 3; i++ {
		cwd = filepath.Dir(cwd)
		configPath := filepath.Join(cwd, defaultConfigFile)
		if _, err := os.Stat(configPath); err == nil {
			return configPath
		}
	}

	// Fall back to default if not found
	return defaultConfigFile
}

func main() {
	// The `update` subcommand replaces this binary; it must run before any flag
	// parsing or configuration loading, and it shares none of the server flags.
	if len(os.Args) > 1 && os.Args[1] == "update" {
		os.Exit(runUpdate(os.Args[2:]))
	}

	// Parse command-line arguments
	configFile := flag.String("c", "config.json", "Database configuration file")
	configPath := flag.String("config", "config.json", "Database configuration file (alternative)")
	transportMode := flag.String("t", "", "Transport mode (stdio, sse, or streamable; defaults to TRANSPORT_MODE or stdio)")
	serverPort := flag.Int("p", 9092, "Server port for HTTP transports")
	serverHost := flag.String("h", "127.0.0.1", "Bind host for HTTP transports")
	allowInsecureSSE := flag.Bool("allow-insecure-sse", false, "Allow legacy SSE without a trusted reverse proxy; never use for shared deployments")
	dbConfigJSON := flag.String("db-config", "", "JSON string with database configuration")
	showVersion := flag.Bool("version", false, "Print the version and exit")
	logLevel := flag.String("log-level", "info", "Log level (debug, info, warn, error)")
	lazyLoading := flag.Bool("lazy-loading", false, "Enable lazy loading: connections established on first use (recommended for 10+ databases)")
	logDir := flag.String("log-dir", "", "Directory for log files (default: ./logs in current directory)")
	unifiedTools := flag.Bool("unified-tools", false, "Register unified tools with database parameter instead of per-database tools")
	healthPort := flag.Int("health-port", 9093, "Port for the /health HTTP endpoint (0 to disable; served in both SSE and Streamable HTTP modes)")
	apiKey := flag.String("api-key", "", "API key required to authenticate HTTP/SSE clients (Authorization: Bearer <key>); visible in the process list, so prefer DB_MCP_API_KEY or DB_MCP_API_KEY_FILE. Empty disables auth. Applied to the streamable HTTP transport; compose with mcp.APIKeyAuth in your own reverse proxy for the SSE transport.")
	stateless := flag.Bool("stateless", false, "Run the streamable HTTP transport in stateless mode without server-side MCP sessions (also configurable via DB_MCP_STATELESS)")
	flag.Parse()

	statelessFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "stateless" {
			statelessFlagSet = true
		}
	})

	if *showVersion {
		fmt.Println(version)
		return
	}

	// Initialize logger with custom log directory
	logger.Initialize(logger.Config{Level: *logLevel, LogDir: *logDir})
	pkgLogger.Initialize(*logLevel)

	// Snapshot the key inputs before config.LoadConfig reads .env, as the key
	// has always been taken from the process environment at startup.
	apiKeyFlag, apiKeyEnv, apiKeyFile := *apiKey, os.Getenv("DB_MCP_API_KEY"), os.Getenv("DB_MCP_API_KEY_FILE")
	if apiKeyFlag != "" {
		logger.Warn("-api-key is visible in the process list; prefer DB_MCP_API_KEY_FILE (for example a Docker or Kubernetes secret) or DB_MCP_API_KEY")
	}

	// Prioritize flags with actual values
	finalConfigPath := *configFile
	if finalConfigPath == "config.json" && *configPath != "config.json" {
		finalConfigPath = *configPath
	}

	// If no specific config path was provided, try to find a config file
	if finalConfigPath == "config.json" {
		possibleConfigPath := findConfigFile()
		if possibleConfigPath != "config.json" {
			logger.Info("Found config file at: %s", possibleConfigPath)
			finalConfigPath = possibleConfigPath
		}
	}

	finalServerPort := *serverPort
	// Set environment variables from command line arguments if provided
	if finalConfigPath != "config.json" {
		if err := os.Setenv("CONFIG_PATH", finalConfigPath); err != nil {
			logger.Warn("Warning: failed to set CONFIG_PATH env: %v", err)
		}
	}
	if *transportMode == "" {
		*transportMode = os.Getenv("TRANSPORT_MODE")
		if *transportMode == "" {
			*transportMode = "stdio"
		}
	} else if err := os.Setenv("TRANSPORT_MODE", *transportMode); err != nil {
		logger.Warn("Warning: failed to set TRANSPORT_MODE env: %v", err)
	}
	if finalServerPort != 9092 {
		if err := os.Setenv("SERVER_PORT", fmt.Sprintf("%d", finalServerPort)); err != nil {
			logger.Warn("Warning: failed to set SERVER_PORT env: %v", err)
		}
	}
	// Set DB_CONFIG environment variable if provided via flag
	if *dbConfigJSON != "" {
		if err := os.Setenv("DB_CONFIG", *dbConfigJSON); err != nil {
			logger.Warn("Warning: failed to set DB_CONFIG env: %v", err)
		}
	}

	// Load configuration after environment variables are set
	cfg, err := config.LoadConfig(*logDir)
	if err != nil {
		logger.Error("Failed to load configuration: %v", err)
		os.Exit(1)
	}

	// Auditing is mandatory when DB_MCP_AUDIT_REQUIRED is set. Checked after
	// LoadConfig so values from .env count too.
	if required := os.Getenv("DB_MCP_AUDIT_REQUIRED"); required == "true" || required == "1" {
		if err := usecase.RequireAuditLog(); err != nil {
			logger.Error("%v", err)
			os.Exit(1)
		}
	}

	// Only the streamable transport uses the API key; resolve it for the
	// transport the configuration selected.
	*apiKey, _, err = resolveAPIKeyForTransport(cfg.TransportMode, apiKeyFlag, apiKeyEnv, apiKeyFile)
	if err != nil {
		logger.Error("%v", err)
		os.Exit(1)
	}

	oidcIssuer := strings.TrimSpace(os.Getenv("DB_MCP_OIDC_ISSUER"))
	agentKeysFile, agentKeysWarning, err := agentKeysSettings(cfg.TransportMode, oidcIssuer, os.Getenv("DB_MCP_AGENT_KEYS_FILE"), *unifiedTools)
	if err != nil {
		logger.Error("%v", err)
		os.Exit(1)
	}
	oidcRolesFile, err := oidcRolesSettings(oidcIssuer, os.Getenv("DB_MCP_OIDC_ROLES_FILE"), *unifiedTools)
	if err != nil {
		logger.Error("%v", err)
		os.Exit(1)
	}
	writeAgentKeysWarning(os.Stderr, agentKeysWarning)
	if agentKeysWarning != "" {
		logger.Warn("%s", agentKeysWarning)
	}
	streamableStateless, statelessWarning, err := streamableStatelessSettings(cfg.TransportMode, *stateless, statelessFlagSet, os.Getenv("DB_MCP_STATELESS"))
	if err != nil {
		logger.Error("%v", err)
		os.Exit(1)
	}
	writeStartupWarning(os.Stderr, statelessWarning)
	if statelessWarning != "" {
		logger.Warn("%s", statelessWarning)
	}
	if err := validateTransportAuth(cfg.TransportMode, *apiKey != "" || agentKeysFile != "", oidcIssuer != "", *allowInsecureSSE); err != nil {
		logger.Error("%v", err)
		os.Exit(1)
	}

	// Pass the already-validated canonical object through unchanged. In
	// particular, result guardrails and resolved SQLite paths must not be
	// reconstructed by a second parser here.
	dbConfig := &dbtools.Config{
		MultiDBConfig: cfg.MultiDBConfig,
		LazyLoading:   *lazyLoading,
	}

	// Ensure database configuration exists
	logger.Info("Using database configuration from: %s", cfg.ConfigPath)
	if *lazyLoading {
		logger.Info("Lazy loading enabled: database connections will be established on first use")
	}

	if err := dbtools.InitDatabase(dbConfig); err != nil {
		logger.Error("Failed to initialize database: %v", err)
		os.Exit(1)
	}

	// Set up signal handling for clean shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// Advertise the release version (ldflags main.version) instead of a stale
	// literal, so MCP clients and `update` agree on what is installed.
	mcp.SetServerVersion(version)
	mcpServer := server.NewMCPServer(
		"DB MCP Server", // Server name
		version,         // Server version
		nil,             // Use default logger
	)

	// Set up Clean Architecture layers
	dbRepo := repository.NewDatabaseRepository()
	dbUseCase := usecase.NewDatabaseUseCase(dbRepo)
	defer dbUseCase.CloseTransactions()
	toolRegistry := mcp.NewToolRegistry(mcpServer, *unifiedTools)

	// Set the database use case in the tool registry
	ctx := context.Background()

	// Debug log: Check database connections before registering tools
	dbIDs := dbUseCase.ListDatabases()
	if len(dbIDs) > 0 {
		logger.Info("Detected %d database connections: %v", len(dbIDs), dbIDs)
		logger.Info("Will dynamically generate database tools for each connection")
	} else {
		logger.Info("No database connections detected")
	}

	// Register tools. Do not fall back to mock tools: a server with no real
	// database configuration is not a safe runnable state.
	if err := toolRegistry.RegisterAllTools(ctx, dbUseCase); err != nil {
		logger.Error("Error registering tools: %v", err)
		os.Exit(1)
	}
	logger.Info("Finished registering tools")

	// If we have databases, display the available tools
	if len(dbIDs) > 0 {
		if *unifiedTools {
			logger.Info("Available unified tools:")
			logger.Info("  - query: Execute SQL queries")
			logger.Info("  - execute: Execute SQL statements")
			logger.Info("  - transaction: Manage transactions")
			logger.Info("  - performance: Analyze query performance")
			logger.Info("  - schema: Get database schema")
			logger.Info("  - list_databases: List all available databases")
			logger.Info("  Available databases: %v", dbIDs)
		} else {
			logger.Info("Available database tools:")
			for _, dbID := range dbIDs {
				logger.Info("  Database %s:", dbID)
				logger.Info("    - query_%s: Execute SQL queries", dbID)
				logger.Info("    - execute_%s: Execute SQL statements", dbID)
				logger.Info("    - transaction_%s: Manage transactions", dbID)
				logger.Info("    - performance_%s: Analyze query performance", dbID)
				logger.Info("    - schema_%s: Get database schema", dbID)
			}
			logger.Info("  Common tools:")
			logger.Info("    - list_databases: List all available databases")
		}
	}

	// Handle transport mode
	switch cfg.TransportMode {
	case "sse":
		if apiKeyFlag != "" || apiKeyEnv != "" || apiKeyFile != "" {
			logger.Warn("An API key (-api-key, DB_MCP_API_KEY or DB_MCP_API_KEY_FILE) is not applied to the legacy Cortex SSE transport; enforce authentication at the trusted proxy")
		}
		logger.Info("Starting SSE server on port %d", cfg.ServerPort)

		// Configure base URL with explicit protocol
		baseURL := fmt.Sprintf("http://%s", net.JoinHostPort(*serverHost, strconv.Itoa(cfg.ServerPort)))
		logger.Info("Using base URL: %s", baseURL)

		// Set logging mode based on configuration
		if cfg.DisableLogging {
			logger.Info("Logging in SSE transport is disabled")
			// Redirect standard output to null device if logging is disabled
			// This only works on Unix-like systems
			if err := os.Setenv("MCP_DISABLE_LOGGING", "true"); err != nil {
				logger.Warn("Warning: failed to set MCP_DISABLE_LOGGING env: %v", err)
			}
		}
		// Set the server address
		mcpServer.SetAddress(net.JoinHostPort(*serverHost, strconv.Itoa(cfg.ServerPort)))

		// Start the dedicated /health HTTP endpoint on a separate port so the
		// MCP SSE server is not blocked by container/orchestrator probes.
		healthServer := startHealthServer(*serverHost, *healthPort, newHealthHandler(len(dbIDs), cfg.TransportMode))

		// Start the server
		errCh := make(chan error, 1)
		go func() {
			logger.Info("Starting server...")
			errCh <- mcpServer.ServeHTTP()
		}()

		// Wait for interrupt or error
		select {
		case err := <-errCh:
			logger.Error("Server error: %v", err)
			os.Exit(1)
		case <-stop:
			logger.Info("Shutting down server...")

			// Create shutdown context
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutdownCancel()

			// Shutdown the server
			if err := mcpServer.Shutdown(shutdownCtx); err != nil {
				logger.Error("Error during server shutdown: %v", err)
			}

			if healthServer != nil {
				if err := healthServer.Shutdown(shutdownCtx); err != nil {
					logger.Error("Error during health endpoint shutdown: %v", err)
				}
			}

			// Roll back agent-owned transactions before closing their pools.
			dbUseCase.CloseTransactions()
			if err := dbtools.CloseDatabase(); err != nil {
				logger.Error("Error closing database connections: %v", err)
			}
		}

	case "stdio":
		// We can only log to stderr in stdio mode - NEVER stdout
		fmt.Fprintln(os.Stderr, "Starting STDIO server - all logging redirected to log files")

		// Use custom log directory if provided, otherwise default to "logs"
		logsDir := *logDir
		if logsDir == "" {
			logsDir = "logs"
		}
		if err := os.MkdirAll(logsDir, 0755); err != nil {
			// Can't use logger.Warn as it might go to stdout
			fmt.Fprintf(os.Stderr, "Failed to create logs directory: %v\n", err)
		}

		// Export environment variables for the stdio server
		_ = os.Setenv("MCP_DISABLE_LOGGING", "true")
		_ = os.Setenv("DISABLE_LOGGING", "true")

		// Ensure standard logger doesn't output to stdout for any imported libraries
		// that use the standard log package
		logFile, err := os.OpenFile(filepath.Join(logsDir, "stdio-server.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create stdio server log file: %v\n", err)
		} else {
			// Redirect all standard logging to the file
			log.SetOutput(logFile)
			defer func() {
				if closeErr := logFile.Close(); closeErr != nil {
					fmt.Fprintf(os.Stderr, "Failed to close log file: %v\n", closeErr)
				}
			}()
		}

		// Critical: Use ServeStdio WITHOUT any console output to stdout
		if err := mcpServer.ServeStdio(); err != nil {
			// Log error to stderr only - never stdout
			fmt.Fprintf(os.Stderr, "STDIO server error: %v\n", err)
			os.Exit(1)
		}
		dbUseCase.CloseTransactions()
		if err := dbtools.CloseDatabase(); err != nil {
			logger.Error("Error closing database connections: %v", err)
		}

	case "streamable":
		logger.Info("Starting streamable HTTP server on port %d", cfg.ServerPort)

		apiScopes := make([]string, 0)
		for _, scope := range strings.Split(os.Getenv("DB_MCP_API_SCOPES"), ",") {
			if scope = strings.TrimSpace(scope); scope != "" {
				apiScopes = append(apiScopes, scope)
			}
		}
		if len(apiScopes) == 0 {
			apiScopes = []string{"db:read"}
		}

		var authMiddleware func(http.Handler) http.Handler
		if oidcIssuer != "" {
			oidcAudience := strings.TrimSpace(os.Getenv("DB_MCP_OIDC_AUDIENCE"))
			if oidcAudience == "" {
				logger.Error("DB_MCP_OIDC_AUDIENCE is required when DB_MCP_OIDC_ISSUER is configured")
				os.Exit(1)
			}
			var roles *mcp.OIDCRoles
			if oidcRolesFile != "" {
				roles, err = mcp.LoadOIDCRoles(oidcRolesFile)
				if err != nil {
					logger.Error("Failed to load DB_MCP_OIDC_ROLES_FILE: %v", err)
					os.Exit(1)
				}
			}
			oidcCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			verifier, err := mcp.NewOIDCVerifier(oidcCtx, oidcIssuer, oidcAudience, roles)
			cancel()
			if err != nil {
				logger.Error("Failed to initialize OIDC verifier: %v", err)
				os.Exit(1)
			}
			// A roles file supplies each token's scopes, so the transport
			// requires none of its own.
			var requiredScopes []string
			if roles == nil {
				requiredScopes = apiScopes
			}
			authMiddleware = mcp.OIDCBearerAuth(verifier, requiredScopes)
		} else if agentKeysFile != "" {
			agentKeys, err := mcp.LoadAgentKeys(agentKeysFile)
			if err != nil {
				logger.Error("Failed to load DB_MCP_AGENT_KEYS_FILE: %v", err)
				os.Exit(1)
			}
			authMiddleware, err = mcp.AgentKeyAuth(agentKeys, *apiKey, apiScopes)
			if err != nil {
				logger.Error("Failed to configure agent key authentication: %v", err)
				os.Exit(1)
			}
		} else {
			authMiddleware = mcp.APIKeyAuthWithScopes(*apiKey, apiScopes)
		}
		streamableHandler := authMiddleware(mcp.NewStreamableHTTPHandlerWithOptions(
			toolRegistry.ServerAdapter().SDKServer(),
			mcp.StreamableHTTPOptions{Stateless: streamableStateless},
		))
		if streamableStateless {
			logger.Info("Streamable HTTP stateless mode enabled (no server-side sessions)")
		}

		mux := http.NewServeMux()
		if err := mcp.MountStreamableRoutes(mux, os.Getenv, apiScopes, streamableHandler); err != nil {
			logger.Error("%v", err)
			os.Exit(1)
		}

		// Same unauthenticated side-port /health probe as SSE, so the image
		// HEALTHCHECK works in Streamable mode too.
		healthServer := startHealthServer(*serverHost, *healthPort, newHealthHandler(len(dbIDs), cfg.TransportMode))

		streamableServer := &http.Server{
			Addr:              net.JoinHostPort(*serverHost, strconv.Itoa(cfg.ServerPort)),
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       60 * time.Second,
			MaxHeaderBytes:    1 << 20,
		}

		go func() {
			logger.Info("Streamable HTTP endpoint ready at POST /mcp on :%d", cfg.ServerPort)
			if err := streamableServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("streamable HTTP server error: %v", err)
			}
		}()

		<-stop
		logger.Info("Shutting down streamable HTTP server...")

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()

		if err := streamableServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("Error during streamable HTTP shutdown: %v", err)
		}
		if healthServer != nil {
			if err := healthServer.Shutdown(shutdownCtx); err != nil {
				logger.Error("Error during health endpoint shutdown: %v", err)
			}
		}
		dbUseCase.CloseTransactions()
		if err := dbtools.CloseDatabase(); err != nil {
			logger.Error("Error closing database connections: %v", err)
		}

	default:
		logger.Error("Invalid transport mode: %s", cfg.TransportMode)
	}

	logger.Info("Server shutdown complete")
}

// writeStartupWarning prints a non-empty warning to w. Stdout carries MCP
// traffic and stdio logs go to a file, so the operator sees it on stderr.
func writeStartupWarning(w io.Writer, warning string) {
	if warning == "" {
		return
	}
	fmt.Fprintln(w, warning) //nolint:errcheck // no other channel exists to report a failed stderr write
}

// writeAgentKeysWarning prints a non-empty warning to w.
func writeAgentKeysWarning(w io.Writer, warning string) {
	writeStartupWarning(w, warning)
}

// oidcRolesSettings resolves DB_MCP_OIDC_ROLES_FILE. Roles reach requests only
// through OIDC, so a roles file without an issuer is refused rather than
// silently ignored, and so is one without -unified-tools. It returns the
// trimmed path ("" when unset).
func oidcRolesSettings(oidcIssuer, path string, unifiedTools bool) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	if strings.TrimSpace(oidcIssuer) == "" {
		return "", fmt.Errorf("DB_MCP_OIDC_ROLES_FILE is set but DB_MCP_OIDC_ISSUER is empty; roles apply only through OIDC")
	}
	if err := requireUnifiedTools(unifiedTools, "DB_MCP_OIDC_ROLES_FILE"); err != nil {
		return "", err
	}
	return path, nil
}

// agentKeysSettings resolves DB_MCP_AGENT_KEYS_FILE for the transport. It
// returns the trimmed path ("" when unset), a warning when a set file is ignored
// because the transport is not streamable HTTP, and an error when the file
// conflicts with OIDC or the unified tools are off.
func agentKeysSettings(transport, oidcIssuer, path string, unifiedTools bool) (string, string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", "", nil
	}
	if transport != "streamable" {
		return "", "DB_MCP_AGENT_KEYS_FILE is ignored: per-agent keys apply only to the streamable HTTP transport", nil
	}
	if strings.TrimSpace(oidcIssuer) != "" {
		return "", "", fmt.Errorf("DB_MCP_AGENT_KEYS_FILE cannot be combined with DB_MCP_OIDC_ISSUER")
	}
	if err := requireUnifiedTools(unifiedTools, "DB_MCP_AGENT_KEYS_FILE"); err != nil {
		return "", "", err
	}
	return path, "", nil
}

// requireUnifiedTools refuses a principal file (source names its environment
// variable) unless -unified-tools is set. Every principal that carries a
// databases list, "*" included, is denied the per-database tool names
// (toolDatabaseAllowed), so without the flag it could call no database tool.
func requireUnifiedTools(unifiedTools bool, source string) error {
	if unifiedTools {
		return nil
	}
	return fmt.Errorf("%s requires the -unified-tools flag: its principals can call only unified tools", source)
}
