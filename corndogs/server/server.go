package server

import (
	"crypto/tls"
	"fmt"
	"github.com/prometheus/client_golang/prometheus"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/clustering"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/implementations"
	"github.com/CatalystCommunity/corndogs/corndogs/server/logging"
	"github.com/CatalystCommunity/corndogs/corndogs/server/metrics"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/postgresstore"
	zlog "github.com/rs/zerolog/log"
)

var listenOn = config.GetEnvOrDefault("CORNDOGS_LISTEN", "0.0.0.0:5080")

var opsListenOn = config.GetEnvOrDefault("CORNDOGS_HTTP_LISTEN", ":8080")

func SetupAndRun() {
	logging.InitLogging()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		defer logging.LogPanic()
		sig := <-signals
		zlog.Log().Str("signal", sig.String()).Msg("server received termination signal")
		// Preserve the signal exit status used by the process supervisor.
		os.Exit(128 + int(sig.(syscall.Signal)))
	}()
	if err := config.ValidateResilience(); err != nil {
		zlog.Fatal().Err(err).Msg("invalid resilience policy")
	}
	if err := store.ConfigureSweep(); err != nil {
		zlog.Fatal().Err(err).Msg("invalid sweep configuration")
	}
	if err := selectStore(); err != nil {
		zlog.Fatal().Err(err).Msg("store selection failed")
	}
	if err := run(); err != nil {
		zlog.Fatal().Err(err).Msg("server exited")
	}
}

func selectStore() error {
	// Cluster settings take precedence because a cluster always wraps a local file store.
	cs := clustering.LoadSettings()
	if !cs.Enabled && (cs.CertFile != "" || cs.KeyFile != "" || cs.CAFile != "") {
		return fmt.Errorf("peer TLS requires CORNDOGS_CLUSTER_ENABLED=true")
	}
	if cs.Enabled {
		wrapped, err := clustering.Setup(cs, filestore.LoadConfig())
		if err != nil {
			return fmt.Errorf("cluster setup: %w", err)
		}
		zlog.Info().Str("node", cs.NodeID).Strs("peers", cs.Peers).Int("ack_count", cs.DurabilityAckCount()).
			Msg("clustering enabled (replicated file backend)")
		store.SetStore(wrapped)
		return nil
	}
	switch config.GetEnvOrDefault("STORAGE_BACKEND", "postgres") {
	case "postgres":
		store.SetStore(postgresstore.PostgresStore{})
	case "file":
		s, err := filestore.New(filestore.LoadConfig())
		if err != nil {
			return err
		}
		store.SetStore(s)
	default:
		return fmt.Errorf("unknown STORAGE_BACKEND %q (want \"postgres\" or \"file\")",
			config.GetEnvOrDefault("STORAGE_BACKEND", "postgres"))
	}
	return nil
}

func startAuthentication(hasTLS bool) (*authenticator, func(), error) {
	var auth *authenticator
	if path := os.Getenv("CORNDOGS_AUTH_TOKEN_FILE"); path != "" {
		if !hasTLS && os.Getenv("CORNDOGS_ALLOW_INSECURE_AUTH") != "true" {
			return nil, nil, fmt.Errorf("token authentication requires RPC TLS")
		}
		interval, err := time.ParseDuration(config.GetEnvOrDefault("CORNDOGS_AUTH_RELOAD_INTERVAL", "10s"))
		if err != nil || interval <= 0 {
			return nil, nil, fmt.Errorf("invalid CORNDOGS_AUTH_RELOAD_INTERVAL")
		}
		var reg prometheus.Registerer
		if config.PrometheusEnabled {
			reg = prometheus.DefaultRegisterer
		}
		auth = newAuthenticator(path, reg)
		if err := auth.reload(true); err != nil {
			return nil, nil, fmt.Errorf("load token file: %w", err)
		}
		stop := auth.watch(interval)
		return auth, stop, nil
	}

	return nil, func() {}, nil
}

func run() error {
	tlsCfg, err := rpcTLSConfig()
	if err != nil {
		return err
	}
	auth, stopAuth, err := startAuthentication(tlsCfg != nil)
	if err != nil {
		return err
	}
	defer stopAuth()
	deferredFunc, err := store.AppStore.Initialize()
	if err != nil {
		zlog.Error().Err(err).Msg("store initialize failed")
		panic(err)
	}
	if deferredFunc != nil {
		defer deferredFunc()
	}

	srv := &implementations.V1Alpha1Server{}
	logResiliencePolicy()
	stopPurge := startReceiptPurge(receiptPurgeInterval)
	defer stopPurge()

	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	if cs, ok := store.AppStore.(*clustering.ClusteredStore); ok {
		http.HandleFunc("GET /cluster/status", cs.Engine().ServeStatus)
	}
	if config.PrometheusEnabled {
		metrics.StartMetricsEndpoint(opsListenOn) // /metrics + /healthz on the ops port
		metrics.InitializeMetrics()
		prometheus.MustRegister(rpcDuration)
		if config.PrometheusQueueSizeEnabled {
			metrics.StartQueueSizeMetric(config.PrometheusQueueSizeInterval, config.PrometheusMetricQueryTimeout)
		}
		if cs, ok := store.AppStore.(*clustering.ClusteredStore); ok {
			metrics.StartClusterMetrics(cs.Engine())
			metrics.StartBoltMetrics(cs.LocalBolt())
		} else if bs, ok := store.AppStore.(*filestore.BoltStore); ok {
			metrics.StartBoltMetrics(bs)
		}
	} else {
		go func() {
			defer logging.LogPanic()
			if err := http.ListenAndServe(opsListenOn, nil); err != nil {
				zlog.Error().Err(err).Msg("ops HTTP listener stopped")
			}
		}()
	}
	if _, ok := store.AppStore.(*clustering.ClusteredStore); ok {
		zlog.Info().Msg("clustering active (TCP StreamCarrier peer transport)")
	}

	ln, err := net.Listen("tcp", listenOn)
	if err != nil {
		return err
	}
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
	}
	zlog.Info().Str("rpc_tcp", listenOn).Str("ops_http", opsListenOn).Bool("tls", tlsCfg != nil).
		Msg("corndogs listening (CSIL-RPC over TCP)")
	return serveRPC(ln, srv, auth)
}
