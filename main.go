package main

import (
	"context"
	"github.com/FCAgreatgoals/nirn-proxy/lib"
	"github.com/hashicorp/memberlist"
	_ "github.com/joho/godotenv/autoload"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var logger = logrus.New()

// token : queue map
var bufferSize = 50

func setupLogger() {
	logLevel := lib.EnvGet("LOG_LEVEL", "info")
	lvl, err := logrus.ParseLevel(logLevel)

	if err != nil {
		panic("Failed to parse log level")
	}

	logger.SetLevel(lvl)
	lib.SetLogger(logger)
}

func initCluster(proxyPort string, manager *lib.QueueManager) *memberlist.Memberlist {
	port := lib.EnvGetInt("CLUSTER_PORT", 7946)

	memberEnv := os.Getenv("CLUSTER_MEMBERS")
	dns := os.Getenv("CLUSTER_DNS")

	if memberEnv == "" && dns == "" {
		logger.Info("Running in stand-alone mode")
		return nil
	}

	logger.Info("Attempting to create/join cluster")
	var members []string
	if memberEnv != "" {
		for _, member := range strings.Split(memberEnv, ",") {
			if member = strings.TrimSpace(member); member != "" {
				members = append(members, member)
			}
		}
	} else {
		// A headless service may only name this node once it is ready.
		ips, err := net.LookupIP(dns)
		for tries := 1; (err != nil || len(ips) == 0) && tries < 10; tries++ {
			logger.WithField("dns", dns).Warn("CLUSTER_DNS gives no address yet, trying again: ", err)
			time.Sleep(3 * time.Second)
			ips, err = net.LookupIP(dns)
		}
		if err != nil {
			logger.Panic(err)
		}

		if len(ips) == 0 {
			logger.Panic("no ips returned by dns")
		}

		for _, ip := range ips {
			members = append(members, ip.String())
		}
	}

	advertiseAddr, err := lib.ResolveAdvertiseAddr(os.Getenv("CLUSTER_ADVERTISE_ADDR"))
	if err != nil {
		logger.WithFields(logrus.Fields{"function": "ResolveAdvertiseAddr"}).Fatal(err)
	}
	return lib.InitMemberList(members, port, proxyPort, advertiseAddr, manager)
}

func main() {
	outboundIp := os.Getenv("OUTBOUND_IP")

	timeout := lib.EnvGetInt("REQUEST_TIMEOUT", 5000)

	disableHttp2 := lib.EnvGetBool("DISABLE_HTTP_2", true)

	globalOverrides := lib.EnvGet("BOT_RATELIMIT_OVERRIDES", "")

	// Off unless asked for: Discord documents 50 requests per second unless
	// support raises it, which BOT_RATELIMIT_OVERRIDES expresses exactly.
	disableGlobalRatelimitDetection := lib.EnvGetBool("DISABLE_GLOBAL_RATELIMIT_DETECTION", true)

	if err := lib.SetDiscordURL(lib.EnvGet("DISCORD_URL", "https://discord.com")); err != nil {
		logger.WithFields(logrus.Fields{"function": "SetDiscordURL"}).Fatal(err)
	}

	lib.ConfigureDiscordHTTPClient(outboundIp, time.Duration(timeout)*time.Millisecond, disableHttp2, globalOverrides, disableGlobalRatelimitDetection)

	port := lib.EnvGet("PORT", "8080")
	bindIp := lib.EnvGet("BIND_IP", "0.0.0.0")

	setupLogger()

	bufferSize = lib.EnvGetInt("BUFFER_SIZE", 50)
	maxBearerLruSize := lib.EnvGetInt("MAX_BEARER_COUNT", 1024)

	lib.SetMaxReserveHold(time.Duration(lib.EnvGetInt("MAX_RESERVE_HOLD", 21600)) * time.Second)

	manager := lib.NewQueueManager(bufferSize, maxBearerLruSize)

	var handler http.Handler = manager.CreateMux()
	telemetry := lib.EnvGetBool("TELEMETRY_MODE", false)
	if telemetry {
		sample, err := strconv.ParseFloat(lib.EnvGet("TELEMETRY_LOG_SAMPLE", "0"), 64)
		if err != nil || sample < 0 || sample > 1 {
			logger.Fatal("TELEMETRY_LOG_SAMPLE must be a number from 0 to 1")
		}
		t := lib.NewTelemetry(lib.TelemetryTransport(outboundIp), sample, prometheus.DefaultRegisterer)
		if every := lib.EnvGetInt("TELEMETRY_SUMMARY_INTERVAL", 300); every > 0 {
			go t.LogSummaries(time.Duration(every) * time.Second)
		}
		handler = t.Handler()
		logger.Info("Telemetry mode: requests go to " + lib.DiscordURL() + " as they come, nothing is held or refused")
	}

	s := &http.Server{
		Addr:              net.JoinHostPort(bindIp, port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       10 * time.Second,
		// A request held back by its reserve is answered once its bucket
		// leaves room, up to MAX_RESERVE_HOLD later.
		WriteTimeout:   max(time.Hour, lib.MaxReserveHold()+time.Minute),
		MaxHeaderBytes: 1 << 20,
	}

	// Read again at each 401, where a mistyped value would stop the proxy.
	lib.EnvGetBool("DISABLE_401_LOCK", false)

	if lib.EnvGetBool("ENABLE_PPROF", false) {
		go lib.StartProfileServer(net.JoinHostPort(bindIp, "7654"))
	}

	if lib.EnvGetBool("ENABLE_METRICS", true) {
		port := lib.EnvGet("METRICS_PORT", "9000")
		go lib.StartMetrics(net.JoinHostPort(bindIp, port))
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		if err := s.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.WithFields(logrus.Fields{"function": "http.ListenAndServe"}).Panic(err)
		}
	}()

	logger.Info("Started proxy on " + s.Addr)

	// Wait for the http server to ready before joining the cluster
	<-time.After(1 * time.Second)
	if !telemetry {
		initCluster(port, manager)
	} else if os.Getenv("CLUSTER_MEMBERS") != "" || os.Getenv("CLUSTER_DNS") != "" {
		logger.Warn("Telemetry mode runs on a single node, ignoring the cluster settings")
	}

	<-done
	logger.Info("Server received shutdown signal")

	logger.Info("Broadcasting leave message to cluster, if in cluster mode")
	manager.Shutdown()

	logger.Info("Gracefully shutting down HTTP server")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := s.Shutdown(ctx); err != nil {
		logger.WithFields(logrus.Fields{"function": "http.Shutdown"}).Error(err)
	}

	logger.Info("Bye bye")
}
