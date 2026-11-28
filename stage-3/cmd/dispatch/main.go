// Command dispatch serves the Dispatch API.
//
// Environment: PORT (default 8080) and DATA_DIR (default /data).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"dispatch/internal/api"
	"dispatch/internal/engine"
	"dispatch/internal/planner"
)

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds | log.LUTC)
	if err := run(); err != nil {
		log.Fatalf("dispatch: %v", err)
	}
}

func run() error {
	port := env("PORT", "8080")
	// The live state is small next to the memory of the machine, so trade memory
	// for fewer collections, with a ceiling well inside the 3 GiB limit.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(200)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(2 << 30)
	}

	e, err := engine.Open(env("DATA_DIR", "/data"), planner.New(planner.Default()))
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           api.New(e),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.Printf("listening on port %s", port)

	select {
	case err := <-failed:
		return err
	case <-stop:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return e.Close()
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
