package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/guaidao2/nullbyte/internal/config"
	"github.com/guaidao2/nullbyte/internal/server"
	"github.com/guaidao2/nullbyte/internal/store"
	"github.com/guaidao2/nullbyte/internal/timeline"
)

const version = "0.2.3"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "timeline":
			runTimeline(os.Args[2:])
			return
		case "timeline-worker":
			// Child-process worker: one assignment in, one result file out.
			// It never starts the HTTP server.
			runTimelineWorker(os.Args[2:])
			return
		}
	}
	var addr string
	flag.StringVar(&addr, "addr", "", "listen address (default from config)")
	flag.StringVar(&addr, "listen", "", "listen address (alias for -addr)")
	flag.StringVar(&addr, "l", "", "listen address (short alias)")
	dataDir := flag.String("data", "", "data directory (default ./data)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
		cfg.Workspace = filepath.Join(*dataDir, "workspace")
	}
	if addr != "" {
		cfg.Listen = addr
	}
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		log.Fatalf("workspace: %v", err)
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	if err := st.RecoverInterrupted(); err != nil {
		log.Fatalf("recovery: %v", err)
	}
	// A paused run has no live worker after a restart; return its claimed
	// assignments to the queue instead of waiting out the lease.
	if tl, err := timeline.New(st); err != nil {
		log.Printf("timeline recovery: %v", err)
	} else if released, err := tl.ReleaseOrphanedAssignments(context.Background()); err != nil {
		log.Printf("timeline recovery: %v", err)
	} else if released > 0 {
		log.Printf("timeline recovery: released %d orphaned assignment(s)", released)
	}
	srv, err := server.New(cfg, st, version)
	if err != nil {
		log.Fatalf("server: %v", err)
	}
	log.Printf("config=%s data=%s workspace=%s", config.Path(), cfg.DataDir, cfg.Workspace)
	if _, ok := cfg.Active(); !ok {
		log.Printf("尚未配置 LLM 端点：在 Web 设置里填写 provider / base URL / API Key / model")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	log.Printf("stopped")
}
