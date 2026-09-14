package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/LunaDeerTech/mcpc/internal/terra"
)

var version = "0.4.3"

// webdist is produced by `make web` and embedded so the production Terra
// process remains a single self-contained binary. A tiny checked-in index
// placeholder keeps direct Go builds useful before the frontend toolchain has
// been run.
//
//go:embed all:webdist
var embeddedWeb embed.FS

func main() {
	if len(os.Args) > 1 && os.Args[1] == "backup" {
		if err := runBackup(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "mcpc-terra backup:", err)
			os.Exit(1)
		}
		return
	}
	if err := runServe(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "mcpc-terra:", err)
		os.Exit(1)
	}
}

func runServe(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := flags.String("listen", envOr("MCPC_LISTEN_ADDR", ":8080"), "HTTP listen address")
	publicURL := flags.String("public-url", os.Getenv("MCPC_PUBLIC_URL"), "canonical public HTTPS URL")
	dataPath := flags.String("data", envOr("MCPC_DATA_PATH", "/data/mcpc.db"), "SQLite database path")
	password := flags.String("admin-password", os.Getenv("MCPC_ADMIN_PASSWORD"), "admin password")
	passwordFile := flags.String("admin-password-file", os.Getenv("MCPC_ADMIN_PASSWORD_FILE"), "file containing admin password")
	artifacts := flags.String("luna-artifacts", envOr("MCPC_LUNA_ARTIFACT_DIR", "artifacts/luna"), "directory containing Luna artifacts")
	versionFlag := flags.String("version", envOr("MCPC_VERSION", version), "server version")
	if err := flags.Parse(args); err != nil {
		return err
	}
	adminPassword, err := resolvePassword(*password, *passwordFile)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*publicURL) == "" {
		return errors.New("MCPC_PUBLIC_URL or --public-url is required")
	}
	web, err := fs.Sub(embeddedWeb, "webdist")
	if err != nil {
		return fmt.Errorf("load embedded web console: %w", err)
	}
	server, err := terra.New(terra.Config{ListenAddr: *listen, PublicURL: *publicURL, AdminPassword: adminPassword, DataPath: *dataPath, LunaArtifactsDir: *artifacts, Version: *versionFlag, Web: web})
	if err != nil {
		return err
	}
	defer server.Close()
	httpServer := &http.Server{Addr: *listen, Handler: server.Handler(), ReadHeaderTimeout: 15 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	err = httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func runBackup(args []string) error {
	flags := flag.NewFlagSet("backup", flag.ContinueOnError)
	output := flags.String("output", "", "backup output path")
	dataPath := flags.String("data", envOr("MCPC_DATA_PATH", "/data/mcpc.db"), "SQLite database path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *output == "" {
		return errors.New("--output is required")
	}
	// Open the SQLite store directly. Constructing a Terra server here would
	// run auth startup logic and could invalidate browser sessions because the
	// backup command intentionally has no access to the serving password.
	db, err := store.Open(*dataPath)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Backup(*output)
}

func resolvePassword(value, file string) (string, error) {
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read admin password file: %w", err)
		}
		value = strings.TrimRight(string(data), "\r\n")
	}
	if value == "" {
		return "", errors.New("MCPC_ADMIN_PASSWORD or MCPC_ADMIN_PASSWORD_FILE is required")
	}
	return value, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
