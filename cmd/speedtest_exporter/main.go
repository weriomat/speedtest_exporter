package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/activation"
	"github.com/danopstech/speedtest_exporter/internal/exporter"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
)

const (
	metricsPath          = "/metrics"
	shutdownDrainTimeout = 10 * time.Second
)

// version can be overridden at build time with:
//
//	-ldflags "-X main.version=1.2.3"
var version = "dev"

func run(ctx context.Context) error {
	listenAddress := flag.String("listen-address", "0.0.0.0", "address to listen on")
	port := flag.String("port", "9090", "listening port to expose metrics on")
	serverID := flag.Int("server_id", -1, "Speedtest.net server ID to run test against, -1 will pick the closest server to your location")
	serverFallback := flag.Bool("server_fallback", false, "If the server_id given is not available, should we fallback to closest available server")
	requestTimeout := flag.Int("timeout", 60, "request timeout for the execution of the speedtest")
	logLevel := flag.String("log-level", "info", "log level (panic, fatal, error, warn, info, debug, trace)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("speedtest_exporter version %s\n", version)
		return nil
	}

	level, err := log.ParseLevel(*logLevel)
	if err != nil {
		return fmt.Errorf("Failed to set log level to %q: %v", *logLevel, err)
	}
	log.SetLevel(level)

	exporter, err := exporter.New(*serverID, *serverFallback, time.Duration(*requestTimeout)*time.Second)
	if err != nil {
		return fmt.Errorf("Failed to create new exporter: %w", err)
	}

	r := prometheus.NewRegistry()
	r.MustRegister(exporter)
	r.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace:   "speedtest_exporter",
			Name:        "build_info",
			Help:        "Build information about speedtest_exporter.",
			ConstLabels: prometheus.Labels{"version": version},
		},
		func() float64 { return 1 },
	))

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>
             <head><title>Speedtest Exporter</title></head>
             <body>
             <h1>Speedtest Exporter</h1>
             <p>Metrics page will take approx 40 seconds to load and show results, as the exporter carries out a speedtest when scraped.</p>
             <p><a href='` + metricsPath + `'>Metrics</a></p>
             <p><a href='/health'>Health</a></p>
             </body>
             </html>`))
	})

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		client := http.Client{
			Timeout: 3 * time.Second,
		}
		_, err := client.Get("https://clients3.google.com/generate_204")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, "No Internet Connection")
		} else {
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, "OK")
		}
	})

	mux.Handle(metricsPath, promhttp.HandlerFor(r, promhttp.HandlerOpts{
		MaxRequestsInFlight: 1,
		Timeout:             time.Duration(*requestTimeout) * time.Second,
	}))

	rawListeners, err := activation.Listeners()
	if err != nil {
		return fmt.Errorf("systemd socket activation: %w", err)
	}

	// activation.Listeners() fills gaps with nil for non-stream sockets.
	listeners := make([]net.Listener, 0, len(rawListeners))
	for _, l := range rawListeners {
		if l == nil {
			continue
		}
		listeners = append(listeners, l)
	}

	if len(rawListeners) > 0 && len(listeners) == 0 {
		return errors.New("systemd socket activation: no usable stream listeners")
	}

	// One slot per Serve goroutine; enough for the single-listener fallback too.
	serveErr := make(chan error, len(listeners)+1)

	addr := *listenAddress + ":" + *port
	server := &http.Server{
		Addr:    addr,
		Handler: mux,
	}

	if len(listeners) > 0 {
		for _, l := range listeners {
			log.Infof("Listening on %s", l.Addr().String())
			go func() {
				serveErr <- server.Serve(l)
			}()
		}
	} else {
		go func() {
			log.Infof("Listening on %s", addr)
			serveErr <- server.ListenAndServe()
		}()
	}

	shutdownServer := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownDrainTimeout)
		defer cancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shut down server: %w", err)
		}
		return nil
	}

	select {
	case <-ctx.Done():
		log.Infof("shutting down with timeout %s", shutdownDrainTimeout)
		return shutdownServer()

	case err := <-serveErr:
		// One listener stopped unexpectedly -> shut down all remaining listeners and drain any in-flight requests.
		shutdownErr := shutdownServer()

		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			if shutdownErr != nil {
				return errors.Join(fmt.Errorf("serve: %w", err), shutdownErr)
			}
			return fmt.Errorf("serve: %w", err)
		}
		return shutdownErr
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	err := run(ctx)
	stop()

	if err != nil {
		log.Errorf("Exporter failed: %s", err)
		os.Exit(1)
	}
}
