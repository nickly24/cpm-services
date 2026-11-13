package main

import (
	"context"
	"cpm/exams/internal/exams"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
)

func main() {
	if err := run(); err != nil {
		code := "migration_failed"
		var api *exams.APIError
		if errors.As(err, &api) {
			code = api.Code
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			code = "migration_interrupted"
		}
		result := map[string]any{"error": code}
		var validation *exams.MigrationValidationError
		if errors.As(err, &validation) {
			result["error"] = "migration_source_invalid"
			result["validation"] = validation
		}
		_ = json.NewEncoder(os.Stderr).Encode(result)
		os.Exit(1)
	}
}
func run() error {
	command := flag.String("command", "inspect", "inspect, status, freeze, copy, verify, activate, abort")
	dsnPath := flag.String("dsn-file", "", "private file containing a MySQL DSN; its contents are never printed")
	org := flag.Int64("organization", 0, "exact organization ID")
	exam := flag.Int64("exam", 0, "exact exam ID")
	runID := flag.String("run", "", "exact migration run ID for copy/verify/activate/abort")
	apply := flag.Bool("apply", false, "execute an explicitly selected write command")
	batch := flag.Int("batch-size", 100, "rows per committed checkpoint (1..1000; pinned at freeze)")
	timeout := flag.Duration("timeout", 5*time.Minute, "maximum duration; interruption preserves committed checkpoints")
	flag.Parse()
	if *org < 1 || *exam < 1 || *dsnPath == "" || *batch < 1 || *batch > 1000 || *timeout <= 0 || flag.NArg() != 0 {
		return exams.Bad("migration_explicit_scope_required")
	}
	write := false
	switch *command {
	case "inspect", "status":
	case "freeze", "copy", "verify", "activate", "abort":
		write = true
	default:
		return exams.Bad("migration_unknown_command")
	}
	if write && !*apply {
		return exams.Bad("migration_apply_required")
	}
	if write && *command != "freeze" && *runID == "" {
		return exams.Bad("migration_run_required")
	}
	raw, err := os.ReadFile(*dsnPath)
	if err != nil {
		return exams.Bad("migration_dsn_file_unreadable")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || cfg.DBName == "" || cfg.Net != "tcp" {
		return exams.Bad("migration_invalid_dsn")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	cfg.ReadTimeout = 30 * time.Second
	cfg.WriteTimeout = 30 * time.Second
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	cfg.Params["charset"] = "utf8mb4"
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	signalCtx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithTimeout(signalCtx, *timeout)
	defer stop()
	if err = db.PingContext(ctx); err != nil {
		return err
	}
	m := exams.MigrationManager{DB: db, BatchSize: *batch}
	var result any
	switch *command {
	case "inspect":
		result, err = m.Inspect(ctx, *org, *exam)
	case "status":
		result, err = m.Status(ctx, *org, *exam)
	case "freeze":
		result, err = m.Freeze(ctx, *org, *exam)
	case "copy":
		result, err = m.Copy(ctx, *org, *exam, *runID)
	case "verify":
		result, err = m.Verify(ctx, *org, *exam, *runID)
	case "activate":
		result, err = m.Activate(ctx, *org, *exam, *runID)
	case "abort":
		result, err = m.Abort(ctx, *org, *exam, *runID)
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
