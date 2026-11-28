// Command casttrace runs the CastTrace transcript API and loads data into its database.
//
//	casttrace serve                      run the HTTP API (applies database migrations first)
//	casttrace ingest [--data s3://bucket/prefix|DIR] [--show S] [--full]
//	                                     build the database from PodcastData (the S3 store, or a local copy)
//	casttrace migrate                    apply database migrations only
//	casttrace version
//
// Settings come from the environment:
//
//	DATABASE_URL               postgres://user:pass@host:5432/db?sslmode=verify-full&sslrootcert=...  (required)
//	PORT                       HTTP port (default 8080)
//	CASTTRACE_API_KEYS         comma-separated API keys clients must send
//	CASTTRACE_ALLOW_ANONYMOUS  "true" to serve without keys (only when CASTTRACE_API_KEYS is empty)
//	CASTTRACE_CORS_ORIGINS     comma-separated browser origins allowed to call the API ("*" for any)
//	CASTTRACE_MIGRATE          "false" to skip migrations when serving
//	CASTTRACE_DATA             default for ingest --data (e.g. s3://casttrace.io-bucket/casttrace/PodcastData)
//	AWS_PROFILE, AWS_REGION    for an s3:// source; credentials are found like the AWS CLI finds them
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"casttrace.io/api/internal/api"
	"casttrace.io/api/internal/db"
	"casttrace.io/api/internal/ingest"
	"casttrace.io/api/internal/store"
)

var version = "dev" // set with -ldflags "-X main.version=..."

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, log)
	case "ingest":
		err = runIngest(ctx, os.Args[2:])
	case "migrate":
		err = migrate(ctx)
	case "version", "--version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Error("fatal", "err", err.Error())
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: casttrace serve | ingest --data s3://bucket/prefix|DIR [--show NAME] [--full] | migrate | version")
}

func openDB(ctx context.Context) (*store.Store, error) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("set DATABASE_URL")
	}
	d, err := db.Open(ctx, driverName, dsn)
	if err != nil {
		return nil, err
	}
	return &store.Store{DB: d}, nil
}

func migrate(ctx context.Context) error {
	s, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer s.DB.Close()
	applied, err := db.Migrate(ctx, s.DB)
	if err == nil {
		fmt.Printf("migrations applied: %d %v\n", len(applied), applied)
	}
	return err
}

func list(env string) []string {
	var out []string
	for _, v := range strings.Split(os.Getenv(env), ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func serve(ctx context.Context, log *slog.Logger) error {
	keys := list("CASTTRACE_API_KEYS")
	anon := os.Getenv("CASTTRACE_ALLOW_ANONYMOUS") == "true"
	if len(keys) == 0 && !anon {
		return errors.New("set CASTTRACE_API_KEYS (or CASTTRACE_ALLOW_ANONYMOUS=true to serve without keys)")
	}
	s, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer s.DB.Close()
	if os.Getenv("CASTTRACE_MIGRATE") != "false" {
		applied, err := db.Migrate(ctx, s.DB)
		if err != nil {
			return fmt.Errorf("migrate: %w (a read-only database user needs CASTTRACE_MIGRATE=false; run migrations with ingest or migrate)", err)
		}
		if len(applied) > 0 {
			log.Info("migrations applied", "names", applied)
		}
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("bad PORT %q", port)
	}
	app := &api.Server{Store: *s, APIKeys: keys, AllowAnonymous: anon, CORSOrigins: list("CASTTRACE_CORS_ORIGINS"), Log: log}
	srv := &http.Server{Addr: ":" + port, Handler: app.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "port", port, "version", version, "api_keys", len(keys), "anonymous", anon && len(keys) == 0)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

func runIngest(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	data := fs.String("data", os.Getenv("CASTTRACE_DATA"), "PodcastData to load: s3://bucket/prefix (the data store) or a local folder")
	shows := fs.String("show", "", "only these shows: folder names or slugs, comma-separated")
	full := fs.Bool("full", false, "re-read every file, not only the ones that changed since the last run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *data == "" {
		return errors.New("ingest needs --data s3://bucket/prefix (or a local PodcastData folder), or CASTTRACE_DATA")
	}
	src, err := ingest.OpenSource(*data)
	if err != nil {
		return err
	}
	s, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer s.DB.Close()
	if _, err := db.Migrate(ctx, s.DB); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	var only []string
	for _, v := range strings.Split(*shows, ",") {
		if v = strings.TrimSpace(v); v != "" {
			only = append(only, v)
		}
	}
	start := time.Now()
	fmt.Printf("ingest from %s%s\n", src.Name(), map[bool]string{true: " (full: every file)", false: ""}[*full])
	st, err := ingest.Run(ctx, s.DB, ingest.Options{Source: src, Shows: only, Full: *full, Log: os.Stdout})
	fmt.Printf("ingest: %s in %s\n", st, time.Since(start).Round(time.Millisecond))
	return err
}
