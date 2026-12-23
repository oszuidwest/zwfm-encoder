// Package main provides an audio streaming application that captures audio from
// digital input and streams to multiple SRT destinations.
//
// Usage:
//
//	encoder [-config path/to/config.json]
//
// If -config is not specified, the encoder looks for config.json in the same
// directory as the binary.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/lame"
	"github.com/oszuidwest/zwfm-encoder/internal/notify"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// app bundles the runtime handles that the platform shell and shutdown need.
type app struct {
	cfg     *config.Config
	encoder *encoder.Encoder
	server  *Server
}

func main() {
	// Redirect slog to a file when stderr is not attached (Windows GUI build);
	// no-op on Unix. First thing in main so even startup errors are captured.
	util.SetupLogging()

	configPath := flag.String("config", "", "Path to config file (default: config.json next to binary)")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		slog.Info("version info", "version", Version, "commit", Commit, "build_time", BuildTime)
		return
	}

	if *configPath == "" {
		execPath, err := os.Executable()
		if err != nil {
			slog.Error("failed to get executable path", "error", err)
			os.Exit(1)
		}
		*configPath = filepath.Join(filepath.Dir(execPath), "config.json")
	}

	slog.Info("using config file", "path", *configPath)

	a, err := startApp(*configPath)
	if err != nil {
		slog.Error("startup failed", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), util.ShutdownSignals()...)
	go notify.RunHeartbeat(ctx, a.cfg.Snapshot().HeartbeatURL, time.Minute)
	runShell(ctx, a)
	// Restore default signal handling so a second Ctrl+C during shutdown
	// force-kills instead of being swallowed.
	stop()

	slog.Info("shutting down")
	shutdown(a)
	slog.Info("shutdown complete")
}

// startApp wires config, encoder, and HTTP server. It starts the encoder and
// the HTTP listener, and returns the handles for the platform shell and
// shutdown to use.
func startApp(configPath string) (*app, error) {
	cfg := config.New(configPath)
	if err := cfg.Load(); err != nil {
		return nil, err
	}

	mp3Version, mp3Err := lame.Version()
	if mp3Err != nil {
		slog.Warn("MP3 streams, recordings and incident dumps are unavailable", "error", mp3Err)
	} else {
		slog.Info("libmp3lame loaded", "version", mp3Version)
	}

	enc, err := encoder.New(cfg, mp3Err == nil, eventlog.DefaultLogPath(cfg.Snapshot().WebPort))
	if err != nil {
		return nil, err
	}
	srv := NewServer(cfg, enc)

	if err := enc.InitRecording(recording.DefaultSpoolDir()); err != nil {
		slog.Error("failed to initialize recording", "error", err)
	}

	if err := enc.Start(); err != nil {
		slog.Error("failed to start encoder", "error", err)
	}

	srv.Start()

	return &app{
		cfg:     cfg,
		encoder: enc,
		server:  srv,
	}, nil
}

// shutdown gracefully stops the HTTP server, encoder, and version checker.
func shutdown(a *app) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := a.server.Stop(shutdownCtx); err != nil {
		slog.Error("HTTP server shutdown error", "error", err)
	}

	if err := a.encoder.Stop(); err != nil {
		slog.Error("error stopping encoder", "error", err)
	}
	if err := a.encoder.Close(); err != nil {
		slog.Error("error closing encoder resources", "error", err)
	}
}
