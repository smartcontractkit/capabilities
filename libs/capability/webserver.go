package capability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/otelhealth"
	"github.com/smartcontractkit/chainlink-common/pkg/services/promhealth"
)

// defaultHTTPPort is where the shared HTTP server listens unless it is told otherwise.
const defaultHTTPPort = 8080

// HTTPConfig is the shared HTTP server: /metrics, /debug/pprof, the health endpoints, and whatever
// routes a service registers on the mux while it is being built - it is not only prometheus's, so
// it is named for the transport it serves rather than for one of its handlers.
type HTTPConfig struct {
	// Port serves /metrics, /debug/pprof, /livez, /startupz, /readyz, /healthz and any routes a
	// service registers.
	Port uint16
}

// newWebServer returns the shared HTTP server as a service.
func newWebServer(lggr logger.Logger, cfg HTTPConfig, mux *http.ServeMux, p *probes) *webService {
	mux.Handle("/metrics", promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	}))

	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	mux.HandleFunc("/livez", healthHandler(p.live))
	mux.HandleFunc("/startupz", healthHandler(p.startup))
	mux.HandleFunc("/readyz", healthHandler(p.ready))
	mux.HandleFunc("/healthz", healthHandler(p.healthy))

	w := &webService{
		lggr: lggr,
		port: cfg.Port,
		server: &http.Server{
			Handler: mux,
			// Reasonable default based on a typical prometheus poll interval of 15s.
			ReadTimeout: 5 * time.Second,
		},
	}
	var eng *services.Engine
	w.Service, eng = services.NewEngine("WebServer", lggr)
	eng.OnStart(w.start)
	eng.OnClose(w.close)

	return w
}

// startWebServer builds the shared HTTP server and starts it - listening is what Start does.
func startWebServer(ctx context.Context, lggr logger.Logger, cfg HTTPConfig, mux *http.ServeMux, p *probes) (*webService, error) {
	w := newWebServer(lggr, cfg, mux, p)
	return w, w.Start(ctx)
}

type webService struct {
	services.Service

	lggr   logger.Logger
	port   uint16
	server *http.Server

	listener net.Listener
}

func (w *webService) start(ctx context.Context) error {
	// An explicit listener resolves port 0 before Serve, so the chosen port can be logged.
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", fmt.Sprintf(":%d", w.port))
	if err != nil {
		return fmt.Errorf("failed to listen on port %d: %w", w.port, err)
	}
	w.listener = listener

	go func() {
		if err := w.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Sugared(w.lggr).Errorw("Metrics and health server stopped", "err", err)
		}
	}()

	w.lggr.Infow("Serving metrics and health endpoints", "address", listener.Addr().String())
	return nil
}

func (w *webService) close() error {
	// closes the listener too
	return w.server.Close()
}

// newHealthChecker returns the health checker as a service. It only exports health metrics; the
// health endpoints do not read it.
//
// client is always a client, never nil: when telemetry is off it is the noop one that is global
// until something replaces it, so the otel hooks are configured either way and simply record
// nothing.
func newHealthChecker(lggr logger.Logger, client *beholder.Client, reporters []services.HealthReporter) (*healthService, error) {
	cfg := promhealth.ConfigureHooks(services.HealthCheckerConfig{})
	newCfg, err := otelhealth.ConfigureHooks(cfg, client.Meter)
	if err != nil {
		return nil, fmt.Errorf("failed to configure health checker otel hooks: %w", err)
	}
	cfg = newCfg

	h := &healthService{checker: cfg.New(), reporters: reporters}
	var eng *services.Engine
	h.Service, eng = services.NewEngine("HealthChecker", lggr)
	eng.OnStart(h.start)
	eng.OnClose(h.close)
	return h, nil
}

func startHealthChecker(ctx context.Context, lggr logger.Logger, client *beholder.Client, reporters []services.HealthReporter) (*healthService, error) {
	h, err := newHealthChecker(lggr, client, reporters)
	if err != nil {
		return nil, err
	}
	return h, h.Start(ctx)
}

type healthService struct {
	services.Service

	checker   *services.HealthChecker
	reporters []services.HealthReporter
}

func (h *healthService) start(context.Context) error {
	if err := h.checker.Start(); err != nil {
		return fmt.Errorf("failed to start health checker: %w", err)
	}
	// Registering reads a reporter's health as it goes, which is why this is here rather than at
	// construction: everything being reported on has to be running by now.
	for _, r := range h.reporters {
		if err := h.checker.Register(r); err != nil {
			// Started but not recorded as started, so nothing else will stop it.
			return errors.Join(
				fmt.Errorf("failed to register %s with the health checker: %w", r.Name(), err),
				h.checker.Close())
		}
	}
	return nil
}

func (h *healthService) close() error { return h.checker.Close() }

// healthHandler answers 200 when ok, and 503 with the failing checks' errors otherwise.
func healthHandler(check func() (bool, map[string]error)) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		ok, errs := check()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		for name, err := range errs {
			if err != nil {
				fmt.Fprintf(w, "%s: %s\n", name, err)
			}
		}
		if ok {
			fmt.Fprintln(w, "ok")
		}
	}
}
