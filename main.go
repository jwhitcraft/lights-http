// Copyright 2025 Jon Whitcraft
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jwhitcraft/lights-http/config"
	"github.com/jwhitcraft/lights-http/controller"
	"github.com/jwhitcraft/lights-http/handlers"
	"github.com/jwhitcraft/lights-http/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const errorRedirectURL = "https://xkcd.com/random/"

// redirectWriter turns 401/404 responses into a redirect. It intercepts the
// status before it is sent and discards the error body that follows.
type redirectWriter struct {
	http.ResponseWriter
	r          *http.Request
	redirected bool
}

func (rw *redirectWriter) WriteHeader(code int) {
	if code == http.StatusNotFound || code == http.StatusUnauthorized {
		rw.redirected = true
		rw.Header().Del("Content-Length")
		http.Redirect(rw.ResponseWriter, rw.r, errorRedirectURL, http.StatusFound)
		return
	}
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *redirectWriter) Write(b []byte) (int, error) {
	if rw.redirected {
		return len(b), nil
	}
	return rw.ResponseWriter.Write(b)
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// Must exceed the slowest handler (status polls can take several seconds).
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
}

func main() {
	os.Exit(run())
}

func run() int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level:     slog.LevelInfo,
		AddSource: true,
	}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("Failed to load config", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	goveeController := controller.NewGoveeController(logger)

	var startErr atomic.Pointer[error]
	go func() {
		if err := goveeController.Start(); err != nil {
			logger.Error("Failed to start controller", "error", err)
			startErr.Store(&err)
		}
	}()

	lightsHandler := &handlers.LightsHandler{
		Controller: goveeController.Controller,
		Logger:     logger,
	}

	healthHandler := &handlers.HealthHandler{
		Controller: goveeController.Controller,
		Logger:     logger,
		StartTime:  time.Now(),
		StartError: func() error {
			if e := startErr.Load(); e != nil {
				return *e
			}
			return nil
		},
	}

	loggingMiddleware := &middleware.LoggingMiddleware{Logger: logger}
	metricsMiddleware := &middleware.MetricsMiddleware{}
	auth := middleware.AuthMiddleware(cfg.BearerToken)

	// Logging and metrics wrap auth so rejected requests are logged and counted too.
	public := func(h http.HandlerFunc) http.Handler {
		return loggingMiddleware.Middleware(metricsMiddleware.Middleware(h))
	}
	protected := func(h http.HandlerFunc) http.Handler {
		return loggingMiddleware.Middleware(metricsMiddleware.Middleware(auth(h)))
	}

	// API server mux
	apiMux := http.NewServeMux()
	apiMux.Handle("/health", public(healthHandler.Health))
	apiMux.Handle("/ready", public(healthHandler.Health))
	apiMux.Handle("/live", public(healthHandler.Live))
	apiMux.Handle("/lights/on", protected(lightsHandler.TurnOn))
	apiMux.Handle("/lights/off", protected(lightsHandler.TurnOff))
	apiMux.Handle("/lights/red", protected(lightsHandler.Red))
	apiMux.Handle("/lights/yellow", protected(lightsHandler.Yellow))
	apiMux.Handle("/lights/orange", protected(lightsHandler.Orange))
	apiMux.Handle("/lights/dark-red", protected(lightsHandler.DarkRed))
	apiMux.Handle("/lights/rgb", protected(lightsHandler.RGB))
	apiMux.Handle("/lights/colortemp", protected(lightsHandler.ColorTemp))
	apiMux.Handle("/lights/brightness", protected(lightsHandler.Brightness))
	apiMux.Handle("/lights/status", protected(lightsHandler.Status))

	// Metrics server mux (no auth, separate port)
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.Handler())

	// Redirect 404 and 401 to xkcd
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiMux.ServeHTTP(&redirectWriter{ResponseWriter: w, r: r}, r)
	})

	metricsAddr := net.JoinHostPort(cfg.Host, cfg.MetricsPort)
	apiAddr := net.JoinHostPort(cfg.Host, cfg.Port)
	apiSrv := newServer(apiAddr, apiHandler)
	metricsSrv := newServer(metricsAddr, metricsMux)

	serverErr := make(chan error, 2)
	logger.Info("Starting servers", "addr", apiAddr, "metrics_addr", metricsAddr)
	go func() { serverErr <- fmt.Errorf("metrics server: %w", metricsSrv.ListenAndServe()) }()
	go func() { serverErr <- fmt.Errorf("api server: %w", apiSrv.ListenAndServe()) }()

	exitCode := 0
	select {
	case <-ctx.Done():
		logger.Info("Shutdown signal received")
	case err := <-serverErr:
		logger.Error("Server failed", "error", err)
		exitCode = 1
	}

	// Stop accepting HTTP requests before shutting down the controller.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range []*http.Server{apiSrv, metricsSrv} {
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("Server shutdown failed", "addr", srv.Addr, "error", err)
		}
	}

	// Controller shutdown can block; don't let it hang the process.
	done := make(chan error, 1)
	go func() { done <- goveeController.Shutdown() }()
	select {
	case err := <-done:
		if err != nil {
			logger.Error("Failed to shutdown controller", "error", err)
		} else {
			logger.Info("Controller shutdown complete")
		}
	case <-shutdownCtx.Done():
		logger.Error("Timed out shutting down controller")
	}
	return exitCode
}
