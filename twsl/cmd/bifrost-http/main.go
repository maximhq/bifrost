// Command bifrost-http is the twsl edition composition root. It runs the OSS
// server and registers edition behaviour through the server's public seams;
// the OSS main and route table stay untouched.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // Calendar log periods need IANA zones and the Alpine image ships none

	_ "go.uber.org/automaxprocs" // Automatically set GOMAXPROCS based on container cgroup limits

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/profiling"
	bifrostServer "github.com/maximhq/bifrost/transports/v2/bifrost-http/server"
	"github.com/twsl/bifrost/twsl/boot"
	twslconfig "github.com/twsl/bifrost/twsl/config"
)

// Version is the edition build version; the build target overrides it with
// -ldflags "-X main.Version=...".
var Version = "v0.1.0-twsl"

var logger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)

var server *bifrostServer.BifrostHTTPServer

func init() {
	defaultHost := os.Getenv("BIFROST_HOST")
	if defaultHost == "" {
		defaultHost = bifrostServer.DefaultHost
	}
	defaultLogLevel := strings.ToLower(os.Getenv("LOG_LEVEL"))
	if defaultLogLevel == "" {
		defaultLogLevel = bifrostServer.DefaultLogLevel
	}
	// The edition embeds no UI assets yet. A twsl UI build can be embedded here
	// later; the OSS UI stays with the OSS build.
	server = bifrostServer.NewBifrostHTTPServer(Version, embed.FS{})
	flag.StringVar(&server.Port, "port", bifrostServer.DefaultPort, "Port to run the server on")
	flag.StringVar(&server.Host, "host", defaultHost, "Host to bind the server to (override with BIFROST_HOST)")
	flag.StringVar(&server.AppDir, "app-dir", bifrostServer.DefaultAppDir, "Application data directory (contains config.json and logs)")
	flag.StringVar(&server.BasePath, "base-path", os.Getenv("BIFROST_BASE_PATH"), "URL path prefix behind a reverse proxy, e.g. /bifrost")
	flag.StringVar(&server.LogLevel, "log-level", defaultLogLevel, "Logger level (debug, info, warn, error)")
	flag.StringVar(&server.LogOutputStyle, "log-style", bifrostServer.DefaultLogOutputStyle, "Logger output type (json or pretty)")
}

func main() {
	flag.Parse()
	fmt.Printf("twsl edition %s\n", Version)

	logger.SetOutputType(schemas.LoggerOutputType(server.LogOutputStyle))
	logger.SetLevel(schemas.LogLevel(server.LogLevel))
	lib.SetLogger(logger)
	bifrostServer.SetLogger(logger)
	handlers.SetLogger(logger)

	pprofServer := profiling.Start()
	ctx := context.Background()
	// Edition settings live in twsl.json next to config.json, never in OSS
	// lib.Config. A missing file is an empty config.
	cfg, err := twslconfig.LoadForDir(bifrostServer.GetDefaultConfigDir(server.AppDir))
	if err != nil {
		logger.Error("failed to load twsl config: %v", err)
		os.Exit(1)
	}
	edition := boot.New(cfg)
	start := time.Now()
	err = server.BootstrapWith(ctx,
		bifrostServer.WithAfterPlugins(edition.AfterPlugins),
		bifrostServer.WithRouteRegistrar(edition.RegisterRoutes),
	)
	if err != nil {
		logger.Error("failed to bootstrap server: %v", err)
		os.Exit(1)
	}
	logger.Info("Time spent in twsl server bootstrap %d ms", time.Since(start).Milliseconds())
	if err := server.Start(); err != nil {
		logger.Error("failed to start server: %v", err)
		os.Exit(1)
	}
	if pprofServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if shutdownErr := pprofServer.Shutdown(shutdownCtx); shutdownErr != nil {
			logger.Warn("pprof server shutdown error: %v", shutdownErr)
		}
	}
	logger.Info("🏁 server stopped")
}
