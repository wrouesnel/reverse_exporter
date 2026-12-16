// Package reverse_exporter implements the reverse_exporter command.
package reverse_exporter //nolint:revive,staticcheck // named for the binary, per golang-template

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/samber/lo"
	"github.com/wrouesnel/reverse_exporter/pkg/config"
	"github.com/wrouesnel/reverse_exporter/pkg/metricproxy"
	"github.com/wrouesnel/reverse_exporter/version"
	"go.uber.org/zap/zapcore"

	"github.com/julienschmidt/httprouter"
	"github.com/wrouesnel/multihttp"

	"github.com/alecthomas/kong"
	"github.com/wrouesnel/ctxstdio"
	"github.com/wrouesnel/reverse_exporter/api"
	"github.com/wrouesnel/reverse_exporter/api/apisettings"

	"go.uber.org/zap"
)

// Name is the name of this binary.
var errRouteConflict = errors.New("route conflicts with another path")

const Name = "reverse_exporter"

// CLIConfig is the command line configuration parsed by kong.
type CLIConfig struct {
	Version   kong.VersionFlag `help:"Show version number"`
	LogLevel  string           `default:"info"             enum:"debug,info,warning,error" help:"Logging Level"`
	LogFormat string           `default:"console"          enum:"console,json"             help:"Logging format"`

	ConfigFile string `default:"reverse_exporter.yml" help:"File to load poller config from"`
}

// kongExit carries an exit code requested by kong (e.g. for --help or --version) out of the
// parser so Entrypoint can return it instead of the process exiting.
type kongExit struct {
	code int
}

// Entrypoint is the real application entrypoint. Tests call it directly, as though
// from the command line; cmd/reverse_exporter calls it with os.Args[1:]. It returns
// when ctx is cancelled or the process is signalled to stop.
func Entrypoint(ctx context.Context, args []string) (exitCode int) {
	defer func() {
		if r := recover(); r != nil {
			exit, ok := r.(kongExit)
			if !ok {
				panic(r)
			}
			exitCode = exit.code
		}
	}()

	var CLI CLIConfig
	vars := kong.Vars{}
	vars["version"] = version.Version
	kongParser, err := kong.New(&CLI,
		kong.Name(Name),
		kong.Writers(ctxstdio.StdOut(ctx), ctxstdio.StdErr(ctx)),
		kong.Exit(func(code int) { panic(kongExit{code: code}) }),
		vars)
	if err != nil {
		_, _ = fmt.Fprintf(ctxstdio.StdErr(ctx), "Failure while building command line parser: %v\n", err)
		return 1
	}

	_, err = kongParser.Parse(args)
	kongParser.FatalIfErrorf(err)

	// Configure logging
	logConfig := zap.NewProductionConfig()
	logConfig.Encoding = CLI.LogFormat
	var logLevel zapcore.Level
	if err := logLevel.UnmarshalText([]byte(CLI.LogLevel)); err != nil {
		panic(err)
	}
	logConfig.Level = zap.NewAtomicLevelAt(logLevel)

	log, err := logConfig.Build()
	if err != nil {
		panic(err)
	}

	// Replace the global logger to enable logging
	zap.ReplaceGlobals(log)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	ctx, cancelFn := context.WithCancel(ctx)
	defer cancelFn()
	go func() {
		select {
		case sig := <-sigCh:
			log.Info("Caught signal - exiting", zap.String("signal", sig.String()))
			cancelFn()
		case <-ctx.Done():
		}
	}()

	appLog := log.With(zap.String("config_file", CLI.ConfigFile))

	cfg, err := config.LoadFromFile(CLI.ConfigFile)
	if err != nil {
		log.Error("Could not parse configuration file:", zap.Error(err))
		return 1
	}

	return run(ctx, appLog, cfg)
}

func run(ctx context.Context, l *zap.Logger, cfg *config.Config) int {
	if cfg == nil {
		l.Error("No config specified - shutting down")
		return 1
	}

	apiConfig := apisettings.APISettings{}
	apiConfig.ContextPath = cfg.Web.ContextPath

	// Setup the web UI
	router := httprouter.New()
	router = api.NewAPIv1(apiConfig, router)

	l.Debug("Begin initializing reverse proxy backends")
	initializedPaths := make(map[string]struct{})
	for _, reverseExporterConfig := range cfg.ReverseExporters {
		routePath := apiConfig.WrapPath(reverseExporterConfig.Path)
		reLog := l.With(zap.String("path", routePath))

		// Check the path as routed: /metrics and /metrics/ are the same route.
		if _, found := initializedPaths[routePath]; found {
			reLog.Error("Exporter paths must be unique")
			return 1
		}

		proxyHandler, perr := metricproxy.NewMetricReverseProxy(ctx, reverseExporterConfig)
		if perr != nil {
			reLog.Error("Error initializing reverse proxy for path", zap.Error(perr))
			return 1
		}

		if err := addRoute(router, routePath, proxyHandler); err != nil {
			reLog.Error("Can't serve an exporter at this path", zap.Error(err))
			return 1
		}

		initializedPaths[routePath] = struct{}{}
	}
	l.Debug("Finished initializing reverse proxy backends")
	l.Info("Initialized backends")

	l.Info("Starting HTTP server")
	webCtx, webCancel := context.WithCancel(ctx)
	server := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: time.Duration(cfg.Web.ReadHeaderTimeout),
	}
	listeners, errCh, listenerErr := multihttp.ListenFunc(lo.Map(cfg.Web.Listen, func(t config.URL, _ int) string {
		return t.String()
	}), server.Serve)
	if listenerErr != nil {
		// Listen closes any listeners it opened before failing. Exit non-zero
		// so supervisors (systemd Restart=on-failure, container restart
		// policies) see the failure.
		l.Error("Error setting up listeners", zap.Error(listenerErr))
		webCancel()
		return 1
	}

	// Log errors from the listener
	go func() {
		listenerErrInfo := <-errCh
		// On the first error, cancel the webCtx to shutdown
		webCancel()
		for {
			l.Error("Error from listener",
				zap.Error(listenerErrInfo.Error),
				zap.String("listener_addr", listenerErrInfo.Listener.Addr().String()))
			// Keep receiving the rest of the errors so we can log them
			listenerErrInfo = <-errCh
		}
	}()
	<-webCtx.Done()
	// Stop serving: close idle and in-flight connections, then the listeners.
	if err := server.Close(); err != nil {
		l.Warn("Error closing HTTP server during shutdown", zap.Error(err))
	}
	for _, listener := range listeners {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			l.Warn("Error closing listener during shutdown", zap.Error(err))
		}
	}

	l.Info("Exiting")
	return 0
}

// addRoute registers handler at path, returning the router's complaint about a
// path which conflicts with another route instead of panicking.
func addRoute(router *httprouter.Router, path string, handler http.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errRouteConflict, r)
		}
	}()
	router.Handler(http.MethodGet, path, handler)
	return nil
}
