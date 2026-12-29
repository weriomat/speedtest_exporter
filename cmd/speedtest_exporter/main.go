package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"sync"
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

func main() {
	listenAddress := flag.String("listen-address", "0.0.0.0", "address to listen on")
	port := flag.String("port", "9090", "listening port to expose metrics on")
	serverID := flag.Int("server_id", -1, "Speedtest.net server ID to run test against, -1 will pick the closest server to your location")
	serverFallback := flag.Bool("server_fallback", false, "If the server_id given is not available, should we fallback to closest available server")
	requestTimeout := flag.Int("timeout", 60, "request timeout for the execution of the speedtest")
	shutdownAfterRequest := flag.Bool("shutdown-after-request", false, "shut down after handling a request (requires systemd socket activation)")
	logLevel := flag.String("log-level", "info", "log level (panic, fatal, error, warn, info, debug, trace)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("speedtest_exporter version %s\n", version)
		return
	}

	level, err := log.ParseLevel(*logLevel)
	if err != nil {
		log.Fatalf("invalid log level %q: %v", *logLevel, err)
	}
	log.SetLevel(level)

	exporter, err := exporter.New(*serverID, *serverFallback, time.Duration(*requestTimeout)*time.Second)
	if err != nil {
		panic(err)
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

	listeners, err := activation.Listeners()
	if err != nil {
		log.Fatal(err)
	}

	if len(listeners) == 1 {
		log.Infof("Found systemd socket, listening on %s", listeners[0].Addr())

		if *shutdownAfterRequest {
			if err := serveOnce(listeners[0], mux); err != nil {
				log.Fatal(err)
			}
		} else {
			server := &http.Server{Handler: mux}

			if err := server.Serve(listeners[0]); err != nil && err != http.ErrServerClosed {
				log.Fatal(err)
			}
		}
	} else {
		if *shutdownAfterRequest {
			log.Warn("-shutdown-after-request has no effect without systemd socket activation")
		}

		addr := *listenAddress + ":" + *port

		log.Infof("Listening on %s", addr)

		log.Fatal(http.ListenAndServe(addr, mux))
	}
}

// serveOnce serves requests on the systemd-activated socket and gracefully
// shuts down after handling a request. The socket itself stays enabled in
// systemd, which starts the service again on the next connection.
func serveOnce(listener net.Listener, handler http.Handler) error {
	var (
		server       *http.Server
		shutdownOnce sync.Once
	)

	server = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r)

			// Shutdown waits for the handler to return and the response to be
			// flushed, so this does not truncate the response.
			shutdownOnce.Do(func() {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), shutdownDrainTimeout)
					defer cancel()

					if err := server.Shutdown(ctx); err != nil {
						log.Errorf("failed to gracefully shut down after request: %v", err)
						_ = server.Close()
					}
				}()
			})
		}),
	}

	err := server.Serve(listener)
	if err == http.ErrServerClosed {
		return nil
	}

	return err
}
