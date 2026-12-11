// Command cloistr-me-migrate applies cloistr-me's migrations at pod start
// (the init container runs it). It applies only the files not yet recorded in
// me_schema_migrations, one starter at a time, and logs each file's timing.
//
// Environment: DB_HOST, DB_PORT, DB_USER, DB_PASSWORD, DB_NAME, DB_SSLMODE
// (default require), MIGRATIONS_DIR (default /app/db/migrations).
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	_ "github.com/lib/pq"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/migrate"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("migrations failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	port, err := strconv.Atoi(env("DB_PORT", "5432"))
	if err != nil {
		return fmt.Errorf("DB_PORT: %w", err)
	}
	cfg := config.DatabaseConfig{
		Host:     env("DB_HOST", "localhost"),
		Port:     port,
		User:     env("DB_USER", "cloistr"),
		Password: os.Getenv("DB_PASSWORD"),
		Database: env("DB_NAME", "cloistr"),
		SSLMode:  env("DB_SSLMODE", "require"),
	}
	if cfg.Password == "" {
		return fmt.Errorf("DB_PASSWORD is required")
	}
	dir := env("MIGRATIONS_DIR", "/app/db/migrations")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := sql.Open("postgres", cfg.ConnectionString())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// psql gets the same server, without the password on its command line.
	conninfo := fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=%s",
		cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.SSLMode)
	r := &migrate.Runner{DB: db, Dir: dir, Apply: migrate.PSQL(conninfo, "PGPASSWORD="+cfg.Password)}

	start := time.Now()
	slog.Info("running database migrations", "dir", dir)
	res, err := r.Run(ctx)
	if err != nil {
		return err
	}
	slog.Info("migrations complete", "applied", len(res.Applied), "already_applied", len(res.Skipped),
		"duration_ms", time.Since(start).Milliseconds())
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
