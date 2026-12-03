package bramble

import (
	"context"
	"flag"
	"fmt"
	log "log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"time"
)

// Main runs the gateway. This function is exported so that it can be reused
// when building Bramble with custom plugins.
func Main() {
	ctx := context.Background()

	var configFiles arrayFlags
	level := new(log.LevelVar)
	flag.Var(&configFiles, "config", "Config file (can appear multiple times)")
	flag.Var(&configFiles, "conf", "deprecated, use -config instead")
	flag.TextVar(level, "loglevel", level, "log level: debug, info, warn, error")
	flag.Parse()

	logger := log.New(log.NewJSONHandler(os.Stderr, &log.HandlerOptions{Level: level}))
	log.SetDefault(logger)

	cfg, err := GetConfig(configFiles)
	if err != nil {
		log.With("error", err).Error("failed to load config")
		os.Exit(1)
	}
	go cfg.Watch()

	shutdown, err := InitTelemetry(ctx, cfg.Telemetry)
	if err != nil {
		log.With("error", err).Error("failed initializing telemetry")
	}

	defer func() {
		log.Info("flushing and shutting down telemetry")
		if err := shutdown(context.Background()); err != nil {
			log.With("error", err).Error("shutting down telemetry")
		}
	}()

	err = cfg.Init()
	if err != nil {
		log.With("error", err).Error("failed to configure")
		os.Exit(1)
	}

	log.With("config", cfg).Debug("configuration")

	gtw := NewGateway(cfg.executableSchema, cfg.plugins)
	RegisterMetrics()

	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	private := newServer("private", cfg.PrivateAddress(), cfg.PrivateTimeouts, gtw.PrivateRouter())
	metrics := newServer("metrics", cfg.MetricAddress(), cfg.DefaultTimeouts, NewMetricsHandler())
	public := newServer("public", cfg.GatewayAddress(), cfg.GatewayTimeouts, gtw.Router(cfg))

	// Bind every port up front so that port conflicts fail fast, before the
	// potentially slow first schema fetch. Once bound, connections are queued
	// by the kernel until the server starts accepting them.
	for _, srv := range []*server{private, metrics, public} {
		if err := srv.listen(); err != nil {
			log.With("error", err, "addr", srv.addr).Error(fmt.Sprintf("failed to bind %s listener", srv.name))
			os.Exit(1)
		}
	}

	var wg sync.WaitGroup
	wg.Add(3)

	// Plugin services are served from the private mux, so it must be serving
	// before the first schema fetch.
	go private.serve(ctx, &wg)
	go metrics.serve(ctx, &wg)

	if err := gtw.ExecutableSchema.UpdateSchema(ctx, true); err != nil {
		log.With("error", err).Error("failed initial schema update")
		os.Exit(1)
	}
	go gtw.UpdateSchemas(cfg.PollIntervalDuration)

	go public.serve(ctx, &wg)

	wg.Wait()
}

type server struct {
	name     string
	addr     string
	srv      *http.Server
	listener net.Listener
}

func newServer(name, addr string, timeouts TimeoutConfig, handler http.Handler) *server {
	return &server{
		name: name,
		addr: addr,
		srv: &http.Server{
			Handler:      handler,
			ReadTimeout:  timeouts.ReadTimeoutDuration,
			WriteTimeout: timeouts.WriteTimeoutDuration,
			IdleTimeout:  timeouts.IdleTimeoutDuration,
		},
	}
}

func (s *server) listen() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	s.listener = ln
	return nil
}

func (s *server) serve(ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()

	go func() {
		log.With("addr", s.listener.Addr().String()).Info(fmt.Sprintf("serving %s handler", s.name))
		if err := s.srv.Serve(s.listener); err != http.ErrServerClosed {
			log.With("error", err).Error("server terminated unexpectedly")
			os.Exit(1)
		}
	}()

	<-ctx.Done()

	timeoutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	log.Info(fmt.Sprintf("shutting down %s handler", s.name))
	if err := s.srv.Shutdown(timeoutCtx); err != nil {
		log.With("error", err).Error("failed shutting down server")
	}
	log.Info(fmt.Sprintf("shut down %s handler", s.name))
}
