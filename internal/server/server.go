// Package server wires up the HTTP server with graceful shutdown.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const shutdownTimeout = 30 * time.Second

// Defaults for the per-connection timeouts. Without them a client can hold a
// connection (and its goroutine) open indefinitely by sending the request
// headers one byte at a time (Slowloris).
const (
	defaultReadHeaderTimeout = 10 * time.Second
	defaultReadTimeout       = 30 * time.Second
)

// Server holds the proxy, admin and optional metrics HTTP servers.
type Server struct {
	proxy   *http.Server
	admin   *http.Server
	metrics *http.Server
	// wg tracks in-flight async goroutines (L1/L2 writes, AccessTracker updates).
	wg sync.WaitGroup
}

// Config for building the server.
type Config struct {
	Host      string
	Port      int
	AdminPort int
	// WriteTimeout bounds the whole response, from the end of the request
	// headers to the last byte written (WRITE_TIMEOUT). It must exceed
	// REQUEST_TIMEOUT, which bounds the handler's own work, and leaves the
	// rest for sending the body, so a client that reads very slowly cannot
	// pin the response buffer in memory indefinitely. 0 disables it.
	WriteTimeout time.Duration
	// ReadHeaderTimeout and ReadTimeout default to defaultReadHeaderTimeout
	// and defaultReadTimeout when zero (overridable for tests).
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
}

// New creates a Server. Call SetHandlers before Run.
func New(cfg Config) *Server {
	readHeader := cfg.ReadHeaderTimeout
	if readHeader == 0 {
		readHeader = defaultReadHeaderTimeout
	}
	read := cfg.ReadTimeout
	if read == 0 {
		read = defaultReadTimeout
	}
	return &Server{
		proxy: &http.Server{
			Addr:              net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port)),
			ReadHeaderTimeout: readHeader,
			ReadTimeout:       read,
			WriteTimeout:      cfg.WriteTimeout,
			IdleTimeout:       60 * time.Second,
		},
		admin: &http.Server{
			Addr:              net.JoinHostPort("127.0.0.1", fmt.Sprintf("%d", cfg.AdminPort)),
			ReadHeaderTimeout: readHeader,
			ReadTimeout:       read,
			IdleTimeout:       60 * time.Second,
		},
	}
}

// SetHandlers wires the HTTP handlers after dependencies are built.
func (s *Server) SetHandlers(proxyMux, adminMux http.Handler) {
	s.proxy.Handler = proxyMux
	s.admin.Handler = adminMux
}

// EnableMetrics isolates scrapes from the localhost-only admin mux.
func (s *Server) EnableMetrics(host string, port int, handler http.HandlerFunc) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", handler)
	s.metrics = &http.Server{
		Addr:              net.JoinHostPort(host, fmt.Sprint(port)),
		Handler:           mux,
		ReadHeaderTimeout: s.proxy.ReadHeaderTimeout,
		ReadTimeout:       s.proxy.ReadTimeout,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       s.proxy.IdleTimeout,
	}
}

// OnShutdown registers f to run when the proxy server starts shutting down,
// before it waits for active requests (http.Server.RegisterOnShutdown; fork
// addition, used to end streamed videos).
func (s *Server) OnShutdown(f func()) {
	s.proxy.RegisterOnShutdown(f)
}

// WaitGroup returns the shared WaitGroup for async goroutine tracking.
func (s *Server) WaitGroup() *sync.WaitGroup {
	return &s.wg
}

// Run starts the servers and blocks until SIGTERM/SIGINT, then shuts down gracefully.
func (s *Server) Run() error {
	servers := map[string]*http.Server{"proxy": s.proxy, "admin": s.admin}
	if s.metrics != nil {
		servers["metrics"] = s.metrics
	}
	errCh := make(chan error, len(servers))
	for name, srv := range servers {
		go func() {
			slog.Info(name+" server listening", "addr", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("%s server: %w", name, err)
			}
		}()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-errCh:
		return err
	case sig := <-quit:
		slog.Info("shutdown signal received", "signal", sig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Stop accepting new connections.
	if err := s.proxy.Shutdown(ctx); err != nil {
		slog.Error("proxy shutdown error", "err", err)
	}
	if err := s.admin.Shutdown(ctx); err != nil {
		slog.Error("admin shutdown error", "err", err)
	}
	if s.metrics != nil {
		if err := s.metrics.Shutdown(ctx); err != nil {
			slog.Error("metrics shutdown error", "err", err)
		}
	}

	// Wait for in-flight async goroutines.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		slog.Info("all async goroutines completed")
	case <-ctx.Done():
		slog.Warn("shutdown timeout: some async goroutines may not have finished")
	}

	return nil
}
