package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aaydin-tr/divisor/core"
	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/monitoring"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/internal/reload"
	"github.com/aaydin-tr/divisor/internal/server"
	cfg "github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/aaydin-tr/divisor/pkg/middleware"
	"go.uber.org/zap"
)

// Injected by goreleaser ldflags on release builds; "dev" otherwise.
var (
	version = "dev"
	commit  = "dev"
)

func main() {
	configFile := flag.String("config", "./config.yaml", "config file, please use absolute path")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("divisor version %s, build %s\n", version, commit)
		return
	}

	logger.InitDefaultLogger()
	zap.S().Infof("divisor version %s, build %s", version, commit)

	// Startup failures must exit non-zero so orchestrators (compose restart
	// policies, k8s CrashLoopBackOff) notice; zap's Fatal exits 1 after
	// syncing the log entry.
	if *configFile == "" {
		zap.S().Fatal("Please provide a config file")
	}

	_, err := os.Stat(*configFile)
	if os.IsNotExist(err) {
		zap.S().Fatalf("This config file does not exist %s", *configFile)
	}

	// Started before the config is read, so an edit made during startup is
	// not missed.
	configFileWatch, err := reload.WatchConfigFile(*configFile, reload.ConfigFileQuietPeriod)
	if err != nil {
		zap.S().Errorf("Config file edits will not Reload divisor, only SIGHUP will: %s", err)
	}

	config, err := cfg.ParseConfigFile(*configFile)
	if err != nil {
		zap.S().Fatal(err)
	}
	zap.S().Info("Parsing config file")
	err = config.PrepareConfig()
	if err != nil {
		zap.S().Fatal(err)
	}
	logger.InitLogger(config.Logging)
	logger.InitAccessLogger(config.Logging.AccessLog)
	zap.S().Info("Config file parsed successfully")

	middlewareExecutor, err := middleware.NewExecutor(config.Middlewares)
	if err != nil {
		zap.S().Fatal(err)
	}

	zap.S().Info("Proxies are being prepared.")
	proxies := core.NewBalancer(config, middlewareExecutor, proxy.NewProxyClient)

	if proxies == nil {
		zap.S().Fatal("No available servers")
	}
	zap.S().Infof("All proxies are ready, divisor will use `%s` algorithm health checker func will trigger every %v", config.Type, config.HealthCheckerTime)

	servedCertificate, getCertificate := loadServedCertificate(&config.Server)

	ln, err := server.Listen(config.GetAddr())
	if err != nil {
		zap.S().Fatalf("Error while starting divisor server %s", err)
	}

	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)
	reloadRequested, certificateReloadRequested := notifyOnSIGHUP(servedCertificate != nil)

	srv, serveErr, err := server.Start(config, proxies, ln, getCertificate)
	if err != nil {
		zap.S().Fatalf("Error while starting divisor server %s", err)
	}

	// Stays nil when monitoring.disabled is set.
	var monitoringServer *monitoring.Server
	if config.Monitoring.Disabled {
		zap.S().Info("Monitoring server is disabled by monitoring.disabled: no dashboard, /stats, /metrics, /healthz or /ready")
	} else {
		monitoringServer, err = monitoring.Start(srv, proxies, servedCertificate, config.GetMonitoringAddr())
		if err != nil {
			zap.S().Fatalf("Error while starting monitoring server %s", err)
		}
	}

	reloader := reload.NewReloader(*configFile, config, proxies)
	go reloadOnEverySignal(reloadRequested, reloader)
	if servedCertificate != nil {
		go reloadCertificateOnEverySignal(certificateReloadRequested, servedCertificate)
	}
	if configFileWatch != nil {
		configFileWatch.StartReloading(reloader)
	}

	select {
	case <-shutdown:
		zap.S().Info("Shutdown signal received, initiating graceful shutdown...")
	case err := <-serveErr:
		// A dead listener is a startup failure the process must not outlive.
		zap.S().Fatalf("Divisor server stopped serving: %s", err)
	}

	stopReloads := func() { stopReloading(configFileWatch, reloader, servedCertificate) }
	if err := performGracefulShutdown(srv, monitoringServer, stopReloads, proxies, config.Server.GracefulShutdownTimeout); err != nil {
		zap.S().Errorf("Error during graceful shutdown: %s", err)
		os.Exit(1)
	}

	zap.S().Info("Divisor server shutdown completed successfully")
}

// loadServedCertificate returns nils with TLS off; a pair that does not load stops divisor from
// starting. The Certificate file check it starts runs until stopReloading.
func loadServedCertificate(serverConfig *cfg.Server) (*certificate.ServedCertificate, server.GetCertificateFunc) {
	if !serverConfig.ServesTLS() {
		return nil, nil
	}
	servedCertificate, err := certificate.LoadServedCertificate(serverConfig.CertFile, serverConfig.KeyFile)
	if err != nil {
		zap.S().Fatalf("Error while loading the TLS certificate %s", err)
	}
	servedCertificate.StartCertificateFileCheck(certificate.CertificateFileCheckInterval)
	return servedCertificate, servedCertificate.GetCertificate
}

// Each SIGHUP consumer gets its own channel, so neither holds back the other (ADR 0012).
// Notify also replaces SIGHUP's default action, which terminates.
func notifyOnSIGHUP(servesTLS bool) (reloadRequested, certificateReloadRequested chan os.Signal) {
	reloadRequested = make(chan os.Signal, 1)
	signal.Notify(reloadRequested, syscall.SIGHUP)
	certificateReloadRequested = make(chan os.Signal, 1)
	if servesTLS {
		signal.Notify(certificateReloadRequested, syscall.SIGHUP)
	}
	return reloadRequested, certificateReloadRequested
}

// The Reloader logs every outcome, so the error needs no handling here.
func reloadOnEverySignal(reloadRequested <-chan os.Signal, reloader *reload.Reloader) {
	for range reloadRequested {
		reloader.Reload(reload.TriggerSIGHUP) //nolint:errcheck
	}
}

// The module logs every outcome, so the error needs no handling here.
func reloadCertificateOnEverySignal(certificateReloadRequested <-chan os.Signal, servedCertificate *certificate.ServedCertificate) {
	for range certificateReloadRequested {
		servedCertificate.Reload(certificate.TriggerSIGHUP) //nolint:errcheck
	}
}

// The certificate closes first: a Reload in flight may be Probing the Backends
// it adds, and the certificate must stay put meanwhile.
func stopReloading(configFileWatch *reload.ConfigFileWatch, reloader *reload.Reloader, servedCertificate *certificate.ServedCertificate) {
	if servedCertificate != nil {
		servedCertificate.Close()
	}
	if configFileWatch != nil {
		configFileWatch.Close()
	}
	reloader.Close()
}

// Order matters: Reloads stop before the Pool does, and the monitoring server
// reads the balancer on every /stats and /metrics request, so it stops before the balancer does. monitoringServer
// is nil when monitoring.disabled is set.
func performGracefulShutdown(srv server.Server, monitoringServer *monitoring.Server, stopReloads func(), balancer types.IBalancer, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// /ready flips to 503 before anything waits, so orchestrator readiness
	// probes stop routing new traffic while requests already being served complete.
	if monitoringServer != nil {
		monitoringServer.MarkNotReady()
	}

	shutdownComplete := make(chan error, 1)

	go func() {
		stopReloads()

		zap.S().Info("Shutting down HTTP server...")
		if err := srv.Shutdown(ctx); err != nil {
			shutdownComplete <- err
			return
		}
		zap.S().Info("HTTP server shutdown completed")

		if monitoringServer != nil {
			zap.S().Info("Shutting down monitoring server...")
			if err := monitoringServer.Shutdown(ctx); err != nil {
				shutdownComplete <- err
				return
			}
			zap.S().Info("Monitoring server shutdown completed")
		}

		// Shutdown the balancer (stop health checkers, close connections)
		zap.S().Info("Shutting down load balancer...")
		if err := balancer.Shutdown(); err != nil {
			shutdownComplete <- err
			return
		}

		zap.S().Info("Load balancer shutdown completed")
		shutdownComplete <- nil
	}()

	// Wait for either shutdown completion or timeout
	select {
	case err := <-shutdownComplete:
		if err != nil {
			return err
		}
		zap.S().Info("Graceful shutdown completed successfully")
		return nil
	case <-ctx.Done():
		zap.S().Warn("Graceful shutdown timeout reached, forcing shutdown")
		return ctx.Err()
	}
}
