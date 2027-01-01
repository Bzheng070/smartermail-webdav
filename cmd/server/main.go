package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"smartermail-webdav/internal/admin"
	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/smartermail"
	"smartermail-webdav/internal/webdav"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[smartermail-webdav] ")

	store, err := config.LoadFromEnvAndFile()
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	client := smartermail.NewClient(store)
	cfg := store.Get()

	if cfg.IsConfigured() {
		initCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if _, err := client.EnsureAuthenticated(initCtx); err != nil {
			log.Printf("warning: initial SmarterMail login failed (%v); you can fix credentials at /_admin", err)
		} else {
			log.Printf("authenticated with SmarterMail at %s as %s", cfg.SmarterMailURL, cfg.SmarterMailUsername)
		}
		cancel()
	} else {
		log.Printf("SmarterMail credentials not configured yet — open http://127.0.0.1%s/_admin in your browser to configure", cfg.ListenAddr)
	}

	davHandler := webdav.NewHandler(store, client)
	adminHandler := admin.NewHandler(store, client)

	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_admin" || strings.HasPrefix(r.URL.Path, "/_admin/") {
			adminHandler.ServeHTTP(w, r)
			return
		}
		davHandler.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           rootHandler,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout & WriteTimeout are intentionally 0 so multi-GB uploads and downloads never time out.
		IdleTimeout: 120 * time.Second,
	}

	go func() {
		log.Printf("server listening on %s (WebDAV at /, Admin UI at /_admin, config=%s)",
			cfg.ListenAddr, cfg.ConfigFile)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("received signal %s, shutting down...", sig)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}
