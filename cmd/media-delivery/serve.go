package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/automaxprocs/maxprocs"

	"github.com/highemerly/media-delivery/internal/assets"
	"github.com/highemerly/media-delivery/internal/response"
	"github.com/highemerly/media-delivery/internal/blacklist"
	"github.com/highemerly/media-delivery/internal/cache/l1"
	"github.com/highemerly/media-delivery/internal/cache/l2"
	"github.com/highemerly/media-delivery/internal/config"
	"github.com/highemerly/media-delivery/internal/converter"
	"github.com/highemerly/media-delivery/internal/fallback"
	"github.com/highemerly/media-delivery/internal/fetcher"
	"github.com/highemerly/media-delivery/internal/handler"
	"github.com/highemerly/media-delivery/internal/middleware"
	"github.com/highemerly/media-delivery/internal/ratelimit"
	"github.com/highemerly/media-delivery/internal/server"
	"github.com/highemerly/media-delivery/internal/store"
	"github.com/highemerly/media-delivery/internal/unwrap"
)

func newServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Start the media proxy server (default command)",
		RunE:  runServe,
	}
}

func runServe(_ *cobra.Command, _ []string) error {
	// Automatically set GOMAXPROCS to match k8s CPU limits.
	maxprocs.Set(maxprocs.Logger(func(f string, a ...interface{}) { //nolint:errcheck
		slog.Debug(fmt.Sprintf(f, a...))
	}))

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	response.SetVersion(version)
	if id := os.Getenv("NMD_INSTANCE_ID"); id != "" {
		response.SetInstance(id)
	}
	setupLogger(cfg.Log.Level)

	// L1 disk cache.
	l1Cache := l1.New(cfg.Cache.Dir)

	// L2 object storage (NoopStore until Phase 3).
	var l2Store l2.Store = l2.NewNoopStore()
	// Fork addition: L2 on a shared filesystem (NFS).
	var l2fs *l2.FSStore
	if cfg.L2.Backend == "fs" {
		l2fs = l2.NewFSStore(cfg.L2.FS)
		l2Store = l2fs
		slog.Info("l2: filesystem backend", "dir", cfg.L2.FS.Dir, "max_bytes", cfg.L2.FS.MaxBytes, "ttl", cfg.L2.FS.TTL)
	}
	// TODO Phase 3: if cfg.S3.Enabled { l2Store = l2.NewS3Store(cfg.S3) }

	// In-memory state stores.
	tracker := store.NewMemoryTracker()
	negCache := store.NewMemoryNegativeCache()
	var circuit store.CircuitBreaker = store.NewNoopCircuitBreaker()
	if cfg.Security.CircuitBreaker.Enabled {
		circuit = store.NewMemoryCircuitBreaker(
			cfg.Security.CircuitBreaker.Threshold,
			cfg.Security.CircuitBreaker.Timeout,
		)
	}

	bl := blacklist.New(
		cfg.Security.BlacklistDomains,
		cfg.Security.BlacklistIPs,
		cfg.Security.BlacklistFile,
	)

	// The shared proxy's own name (CDN_NAME) and the tenants' /proxy/ are
	// unwrapped instead of fetched (fork addition). The fetcher uses the same
	// matcher on redirect targets: an instance's avatar route redirects to the
	// shared proxy, which must be unwrapped rather than refused.
	var unwrapper *unwrap.Unwrapper
	if cfg.Server.CDNName != "" || len(cfg.Security.UnwrapHosts) > 0 {
		var self []string
		if cfg.Server.CDNName != "" {
			self = []string{cfg.Server.CDNName}
		}
		unwrapper = unwrap.New(self, cfg.Security.UnwrapHosts, cfg.Security.UnwrapMaxDepth)
	}

	// HTTP fetcher with SSRF guard. The blacklist is also enforced on
	// redirect targets and on the IPs the fetcher connects to.
	fetchCfg := fetcher.Config{
		Timeout:             cfg.Fetch.Timeout,
		MaxRedirects:        cfg.Fetch.MaxRedirects,
		MaxFileSize:         cfg.Fetch.MaxFileSize,
		AllowedPrivateCIDRs: cfg.Security.AllowedPrivateCIDRs,
		CDNName:             cfg.Server.CDNName,
		Version:             version,
		UserAgent:           cfg.Fetch.UserAgent,
		Denylist:            bl,
	}
	if unwrapper != nil {
		fetchCfg.Proxies = unwrapper
	}
	fetch := fetcher.New(fetchCfg)

	// Image converter (libvips).
	conv := converter.New(converter.Config{
		Concurrency:    cfg.Convert.Concurrency,
		WebPQuality:    cfg.Convert.WebPQuality,
		PNGCompression: cfg.Convert.PNGCompression,
		AnimQuality:    cfg.Convert.AnimQuality,
		AVIFQuality:    cfg.Convert.AVIFQuality,
		AVIFSpeed:      cfg.Convert.AVIFSpeed,
		AnimMaxSize:    cfg.Convert.AnimMaxSize,
		MaxPixels:      cfg.Convert.MaxPixels,
	})
	defer converter.Shutdown()

	// Build server (WaitGroup is fixed from here).
	srv := server.New(server.Config{
		Host:         cfg.Server.Host,
		Port:         cfg.Server.Port,
		AdminPort:    cfg.Admin.Port,
		WriteTimeout: cfg.Server.WriteTimeout,
	})

	fb := fallback.New(
		cfg.Fallback.Avatar,
		cfg.Fallback.Emoji,
		cfg.Fallback.Badge,
		cfg.Fallback.Default,
	)

	// cancelBg is called after srv.Run() returns (i.e. after SIGTERM/SIGINT)
	// so that all background goroutines exit cleanly before the process ends.
	ctx, cancelBg := contextWithCancel()
	defer cancelBg()

	// Streamed videos end as soon as shutdown starts (fork addition): they
	// can last longer than the shutdown window.
	streamCtx, cancelStreams := contextWithCancel()
	defer cancelStreams()
	srv.OnShutdown(cancelStreams)

	var backoff *ratelimit.HostBackoff
	if cfg.RateLimit.HostBackoff {
		backoff = ratelimit.NewHostBackoff()
	}

	deps := handler.Deps{
		L1:          l1Cache,
		L2:          l2Store,
		Tracker:     tracker,
		NegCache:    negCache,
		Circuit:     circuit,
		Fetcher:     fetch,
		Converter:   conv,
		Fallback:    fb,
		Blacklist:   bl,
		Unwrap:      unwrapper,
		Backoff:     backoff,
		WG:          srv.WaitGroup(),
		Cfg:         cfg,
		StreamCtx:   streamCtx,
		ShutdownCtx: ctx,
	}

	// Proxy mux.
	proxyMux := http.NewServeMux()
	proxyHandler := handler.NewProxyHandler(deps)

	var proxyChain http.Handler = proxyHandler
	proxyChain = middleware.CDNLoop(cfg.Server.CDNName)(proxyChain)
	proxyChain = middleware.Timeout(cfg.Server.RequestTimeout)(proxyChain)
	proxyChain = middleware.Recovery(proxyChain)

	proxyMux.Handle("/proxy/", proxyChain)
	proxyMux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(assets.RobotsTxt) //nolint:errcheck
	})
	proxyMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Admin mux (localhost only, not exposed externally).
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("/stats", makeStatsHandler(l1Cache, tracker, negCache, circuit, cfg))
	adminMux.HandleFunc("/stats/circuit-breaker", makeCircuitBreakerStatsHandler(circuit))
	adminMux.HandleFunc("/stats/negative-cache", makeNegativeCacheStatsHandler(negCache))
	adminMux.HandleFunc("/cache", makePurgeAllHandler(l1Cache, l2Store, tracker))
	adminMux.HandleFunc("/cache/", makePurgeHandler(l1Cache, l2Store))

	srv.SetHandlers(proxyMux, adminMux)
	if cfg.Server.MetricsPort != 0 {
		srv.EnableMetrics(cfg.Server.Host, cfg.Server.MetricsPort, proxyHandler.Metrics)
	}

	// Start background goroutines.
	go l1.NewCleaner(l1Cache, tracker,
		cfg.Cache.MaxBytes, cfg.Cache.TargetBytes,
		5*time.Minute,
	).Run(ctx)
	go runNegCacheGC(ctx, negCache)
	if l2fs != nil {
		go l2fs.RunCleaner(ctx)
	}
	if backoff != nil {
		go runBackoffGC(ctx, backoff)
	}
	if cfg.Security.CircuitBreaker.Enabled {
		go runCircuitBreakerGC(ctx, circuit)
	}

	return srv.Run()
}

func setupLogger(level string) {
	var l slog.Level
	switch level {
	case "DEBUG":
		l = slog.LevelDebug
	case "WARN":
		l = slog.LevelWarn
	case "ERROR":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l})))
}
