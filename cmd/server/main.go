package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"smartermail-webdav/internal/admin"
	"smartermail-webdav/internal/config"
	"smartermail-webdav/internal/s3api"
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
			log.Printf("authenticated with SmarterMail at %s as %s (concurrency=%d, verify=%v)",
				cfg.SmarterMailURL, cfg.SmarterMailUsername, cfg.UploadConcurrency, cfg.VerifyUpload)
		}
		cancel()
	} else {
		log.Printf("SmarterMail credentials not configured yet — open http://<host-ip>:18080/_admin in your browser to configure")
	}

	davHandler := webdav.NewHandler(store, client)
	adminHandler := admin.NewHandler(store, client)
	s3Handler := s3api.NewHandler(store, client)

	janitorCtx, janitorCancel := context.WithCancel(context.Background())
	defer janitorCancel()
	s3Handler.StartJanitor(janitorCtx, 24*time.Hour)

	rootHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_admin" || strings.HasPrefix(r.URL.Path, "/_admin/") {
			adminHandler.ServeHTTP(w, r)
			return
		}
		davHandler.ServeHTTP(w, r)
	})

	davSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           rootHandler,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout & WriteTimeout are intentionally 0 so multi-GB uploads and downloads never time out.
		IdleTimeout: 120 * time.Second,
	}

	s3Srv := &http.Server{
		Addr:              cfg.S3ListenAddr,
		Handler:           s3Handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("WebDAV + Admin server listening on %s (WebDAV at /, Admin UI at /_admin, config=%s)",
			cfg.ListenAddr, cfg.ConfigFile)
		if err := davSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("WebDAV server error: %v", err)
		}
	}()

	go func() {
		log.Printf("S3 gateway listening on %s (enabled=%v, bucket=%s, ready=%v)",
			cfg.S3ListenAddr, cfg.S3Enabled, cfg.S3Bucket, cfg.IsS3Ready())
		if err := s3Srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("S3 server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("received signal %s, shutting down...", sig)
	janitorCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := davSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("WebDAV graceful shutdown error: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		if err := s3Srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("S3 graceful shutdown error: %v", err)
		}
	}()
	wg.Wait()
}
