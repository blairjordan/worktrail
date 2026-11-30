package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"

	"github.com/blairjordan/worktrail/internal/auth"
	"github.com/blairjordan/worktrail/internal/cli"
	"github.com/blairjordan/worktrail/internal/identity"
	"github.com/blairjordan/worktrail/internal/state"
	"github.com/blairjordan/worktrail/internal/transport"
	"github.com/blairjordan/worktrail/internal/ui"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] != "serve" {
		return cli.Run(args)
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := flags.String("listen", "127.0.0.1:8472", "HTTP listen address")
	issuer := flags.String("public-url", "http://localhost:8472", "externally visible HTTPS origin (HTTP allowed on localhost)")
	dir := flags.String("data", "./data", "directory for the SQLite database")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected serve argument %q", flags.Arg(0))
	}
	origin, err := auth.PublicOrigin(*issuer)
	if err != nil {
		return fmt.Errorf("invalid --public-url: %w", err)
	}
	if net.ParseIP(origin.Hostname()) != nil {
		return errors.New("public-url requires a DNS hostname for passkeys; use localhost for development")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, dialect, err := openDatabase(ctx, *dir, os.Getenv("WORKTRAIL_POSTGRES_DSN"))
	if err != nil {
		return err
	}
	defer db.Close()
	handler, people, err := newServerHandler(ctx, db, dialect, origin)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	setup, err := people.PrepareSetup(ctx)
	if err != nil {
		return err
	}
	if setup != "" {
		fmt.Fprintf(os.Stderr, "Owner setup (private, one use): %s\n", setup)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(drain)
		close(stopped)
	}()
	log.Printf("Serving %s on %s", origin, listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-stopped
		return nil
	}
	return err
}

func newServerHandler(ctx context.Context, db *sql.DB, dialect string, origin *url.URL) (http.Handler, *identity.Service, error) {
	store, err := state.New(db, dialect)
	if err != nil {
		return nil, nil, err
	}
	grants, err := auth.New(db, dialect, origin.String())
	if err != nil {
		return nil, nil, err
	}
	people, err := identity.New(ctx, db, dialect, origin.String())
	if err != nil {
		return nil, nil, err
	}
	people.SetOwnerProvisioner(func(ctx context.Context, userID string) error {
		return grants.AddMember(ctx, "personal", userID, "owner")
	})
	people.SetInviteProvisioner(func(ctx context.Context, userID, workspace, role string) error {
		return grants.AddMember(ctx, workspace, userID, role)
	})
	people.SetInviteAuthorizer(grants.CanInvite)
	grants.SetIdentity(people)
	mux := http.NewServeMux()
	people.Register(mux)
	grants.Register(mux)
	ui.Register(mux)
	transport.Register(mux, store, grants, origin.String())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auth.MatchesHost(origin, r.Host) && !localHealthProbe(r) {
			http.Error(w, "unexpected host", http.StatusBadRequest)
			return
		}
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		mux.ServeHTTP(w, r)
	}), people, nil
}

// The container probes its own listener even when clients use a public host.
func localHealthProbe(r *http.Request) bool {
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
		r.URL.EscapedPath() != "/healthz" || r.URL.RawQuery != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

func openDatabase(ctx context.Context, dir, postgres string) (*sql.DB, string, error) {
	driver, dsn := "postgres", postgres
	if postgres == "" {
		driver = "sqlite"
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, "", err
		}
		path, err := filepath.Abs(filepath.Join(dir, "state.sqlite"))
		if err != nil {
			return nil, "", err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, "", err
		}
		if err := file.Close(); err != nil {
			return nil, "", err
		}
		u := &url.URL{Scheme: "file", Path: path}
		q := u.Query()
		q.Add("_pragma", "foreign_keys(1)")
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Set("_txlock", "immediate")
		u.RawQuery = q.Encode()
		dsn = u.String()
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, "", err
	}
	if driver == "sqlite" {
		db.SetMaxOpenConns(4)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, "", fmt.Errorf("opening %s database failed", driver)
	}
	return db, driver, nil
}
