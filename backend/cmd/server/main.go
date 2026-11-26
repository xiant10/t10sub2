package main

//go:generate go run github.com/google/wire/cmd/wire

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/setup"
	"github.com/Wei-Shaw/sub2api/internal/web"

	"github.com/gin-gonic/gin"
)

//go:embed VERSION
var embeddedVersion string

// Build-time variables (can be set by ldflags)
var (
	Version   = ""
	Commit    = "unknown"
	Date      = "unknown"
	BuildType = "source" // "source" for manual builds, "release" for CI builds (set by ldflags)
)

func init() {
	// 如果 Version 已通过 ldflags 注入（例如 -X main.Version=...），则不要覆盖。
	if strings.TrimSpace(Version) != "" {
		return
	}

	// 默认从 embedded VERSION 文件读取版本号（编译期打包进二进制）。
	Version = strings.TrimSpace(embeddedVersion)
	if Version == "" {
		Version = "0.0.0-dev"
	}
}

// initLogger configures the default slog handler based on gin.Mode().
// In non-release mode, Debug level logs are enabled.
func main() {
	logger.InitBootstrap()
	defer logger.Sync()

	// Parse command line flags
	setupMode := flag.Bool("setup", false, "Run setup wizard in CLI mode")
	showVersion := flag.Bool("version", false, "Show version information")
	credentials := flag.String("credentials", "", "Stored provider secrets: 'status', or 'decrypt' (stop the server first)")
	flag.Parse()

	if *showVersion {
		log.Printf("Sub2API %s (commit: %s, built: %s)\n", Version, Commit, Date)
		return
	}

	if *credentials != "" {
		if err := runCredentialsCommand(*credentials); err != nil {
			log.Fatalf("Credentials: %v", err)
		}
		return
	}

	// CLI setup mode
	if *setupMode {
		if err := setup.RunCLI(); err != nil {
			log.Fatalf("Setup failed: %v", err)
		}
		return
	}

	// Check if setup is needed
	if setup.NeedsSetup() {
		// Check if auto-setup is enabled (for Docker deployment)
		if setup.AutoSetupEnabled() {
			log.Println("Auto setup mode enabled...")
			if err := setup.AutoSetupFromEnv(); err != nil {
				log.Fatalf("Auto setup failed: %v", err)
			}
			// Continue to main server after auto-setup
		} else {
			log.Println("First run detected, starting setup wizard...")
			runSetupServer()
			return
		}
	}

	// Normal server mode
	runMainServer()
}

func runSetupServer() {
	r := gin.New()
	r.Use(middleware.Recovery())
	r.Use(middleware.CORS(config.CORSConfig{}))
	r.Use(middleware.SecurityHeaders(config.CSPConfig{Enabled: true, Policy: config.DefaultCSPPolicy}, nil))

	// Register setup routes
	setup.RegisterRoutes(r)

	// Serve embedded frontend if available
	if web.HasEmbeddedFrontend() {
		r.Use(web.ServeEmbeddedFrontend())
	}

	// Get server address from config.yaml or environment variables (SERVER_HOST, SERVER_PORT)
	// This allows users to run setup on a different address if needed
	addr := config.GetServerAddress()
	log.Printf("Setup wizard available at http://%s", addr)
	log.Println("Complete the setup wizard to configure Sub2API")

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	server := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		Protocols:         protocols,
	}

	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("Failed to start setup server: %v", err)
	}
}

func runMainServer() {
	cfg, err := config.LoadForBootstrap()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	if err := logger.Init(logger.OptionsFromConfig(cfg.Log)); err != nil {
		log.Fatalf("Failed to initialize logger: %v", err)
	}
	if cfg.RunMode == config.RunModeSimple {
		log.Println("⚠️  WARNING: Running in SIMPLE mode - billing and quota checks are DISABLED")
	}

	if err := egress.Configure(cfg.Gateway.Egress.Options()); err != nil {
		log.Fatalf("Failed to configure egress gateway: %v", err)
	}
	if egress.Enabled() {
		if addr := egress.Display(); addr != "" {
			log.Printf("Provider calls without an account proxy use egress gateway %s", addr)
		} else {
			log.Println("Provider calls without an account proxy are refused (gateway.egress.require_proxy)")
		}
	}

	hub, err := startEgressHub(cfg.Gateway.Egress.Hub)
	if err != nil {
		log.Fatalf("Failed to start egress hub: %v", err)
	}

	buildInfo := handler.BuildInfo{
		Version:   Version,
		BuildType: BuildType,
	}

	app, err := initializeApplication(buildInfo)
	if err != nil {
		log.Fatalf("Failed to initialize application: %v", err)
	}
	defer app.Cleanup()
	if hub != nil {
		defer hub.Close()
		app.Server.Handler = hub.Wrap(app.Server.Handler)
		if err := app.Egress.Start(context.Background(), hub); err != nil {
			log.Fatalf("Failed to start egress gateways: %v", err)
		}
	}
	// Before the first request: private accounts must be known.
	if err := app.UserAccounts.Start(context.Background()); err != nil {
		log.Fatalf("Failed to load account owners: %v", err)
	}
	if app.PluginManager != nil {
		if err := app.PluginManager.Start(context.Background()); err != nil {
			log.Printf("Plugin manager started in degraded state: %v", err)
		}
	}
	if app.PromptAudit != nil {
		if err := app.PromptAudit.Start(context.Background()); err != nil {
			// Startup continues so unrelated APIs stay up. Fail-closed (unavailable)
			// applies only when a persisted blocking policy was observed; without
			// blocking intent, Prompt Audit stays ModeOff so the gateway remains
			// usable and administrators can still disable the feature (#4560).
			log.Printf("Prompt Audit started in degraded state: %v", err)
		}
	}

	// 启动服务器
	go func() {
		if err := app.Server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Failed to start server: %v", err)
		}
	}()

	log.Printf("Server started on %s", app.Server.Addr)

	// 等待中断信号
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := app.Server.Shutdown(ctx); err != nil {
		log.Printf("Server forced to shutdown: %v", err)
	}

	log.Println("Server exited")
}

// startEgressHub opens the proxy ports of the configured gateways. It returns nil
// when there are none and users may not run their own.
func startEgressHub(cfg config.GatewayEgressHubConfig) (*egresstunnel.Hub, error) {
	devices, err := egresstunnel.ParseDevices(cfg.Devices)
	if err != nil || (len(devices) == 0 && !cfg.Enabled) {
		return nil, err
	}
	hub := egresstunnel.NewHub(egresstunnel.Settings{}, nil)
	for _, d := range devices {
		if err := hub.Add(d); err != nil {
			hub.Close()
			return nil, err
		}
		log.Printf("Egress gateway %s: proxy at http://%s", d.ID, d.Addr())
	}
	egress.SetManaged(hub.Lookup)
	return hub, nil
}

// runCredentialsCommand reports on stored provider secrets or undoes their
// encryption. Encrypting happens at startup when a key is configured.
func runCredentialsCommand(command string) error {
	cfg, err := config.LoadForBootstrap()
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	switch command {
	case "status":
	case "decrypt":
		n, err := repository.DecryptStoredCredentials(ctx, db, cfg.Credentials.EncryptionKey)
		if err != nil {
			return err
		}
		fmt.Printf("decrypted %d accounts; remove CREDENTIALS_ENCRYPTION_KEY before starting the server\n", n)
	default:
		return fmt.Errorf("unknown command %q (status, decrypt)", command)
	}
	st, err := repository.GetCredentialEncryptionStatus(ctx, db)
	if err != nil {
		return err
	}
	fmt.Printf("accounts with plain secrets: %d, with encrypted secrets: %d, key ids: %v\n", st.PlainAccounts, st.EncryptedAccounts, st.KeyIDs)
	return nil
}
