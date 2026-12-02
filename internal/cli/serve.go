package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func init() {
	Register(Command{Name: "serve", Summary: "Run the gateway", Run: runServe})
}

func runServe(args []string, io IO) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeContext(ctx, args, io)
}

// runServeContext is serve with a caller-controlled lifetime (tests).
func runServeContext(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("serve", io)
	listen := fs.String("listen", envOr("HATCHYARD_LISTEN", ":8080"), "address to listen on (or HATCHYARD_LISTEN)")
	dbPath := fs.String("db", envOr("HATCHYARD_DB", "/var/lib/hatchyard/gateway.db"), "SQLite file (or HATCHYARD_DB)")
	keyFile := fs.String("master-key-file", envOr("HATCHYARD_MASTER_KEY_FILE", ""), "file holding the 32-byte master key (or HATCHYARD_MASTER_KEY_FILE)")
	retain := fs.Int("retain-days", envInt("HATCHYARD_RETAIN_DAYS", 90), "days of audit log to keep")
	perMinute := fs.Int("calls-per-minute", envInt("HATCHYARD_CALLS_PER_MINUTE", 600), "calls a minute each key may make")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *keyFile == "" {
		return fail(io, errors.New("the gateway needs its master key: pass --master-key-file or set HATCHYARD_MASTER_KEY_FILE"))
	}
	masterKey, err := gateway.LoadMasterKey(*keyFile)
	if err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o750); err != nil {
		return fail(io, fmt.Errorf("the database folder could not be created: %v", err))
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return fail(io, fmt.Errorf("the database could not be opened: %v", err))
	}
	defer st.Close()
	secrets, err := gateway.NewSecrets(st, masterKey)
	if err != nil {
		return fail(io, err)
	}
	g, err := gateway.New(st, gateway.Options{Secrets: secrets, CallsPerMinute: *perMinute, OnAuditError: func(err error) {
		fmt.Fprintln(io.Stderr, "hatchyard: the audit log could not be written: "+err.Error())
	}})
	if err != nil {
		return fail(io, err)
	}
	if err := bootstrapOperator(ctx, g, st, io); err != nil {
		return fail(io, err)
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fail(io, fmt.Errorf("could not listen on %s: %v", *listen, err))
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintf(io.Stderr, "hatchyard gateway listening on %s\n", ln.Addr())
	go prune(ctx, g, *retain, io)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
		return 0
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		return fail(io, err)
	}
}

// bootstrapOperator makes sure an operator key exists. With
// HATCHYARD_BOOTSTRAP_KEY_SHA256 set (the installer's way), the key with that
// hash is created silently. Otherwise, on an empty store, a key is generated
// and printed once.
func bootstrapOperator(ctx context.Context, g *gateway.Gateway, st *store.Store, io IO) error {
	has, err := st.HasOperatorKey()
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	if hash := os.Getenv("HATCHYARD_BOOTSTRAP_KEY_SHA256"); hash != "" {
		if len(hash) != 64 {
			return errors.New("HATCHYARD_BOOTSTRAP_KEY_SHA256 must be 64 hex characters")
		}
		_, err := st.InsertKey("operator", hash, []string{gateway.OperatorGrant})
		return err
	}
	keys, err := st.ListKeys()
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		// Keys exist but none is an operator: do not invent one silently.
		return errors.New("this gateway has keys but no operator key; set HATCHYARD_BOOTSTRAP_KEY_SHA256 to create one")
	}
	plain, _, err := g.CreateKey(ctx, "operator", []string{gateway.OperatorGrant})
	if err != nil {
		return err
	}
	fmt.Fprintf(io.Stdout, "Your operator key (shown once, store it safely): %s\n", plain)
	return nil
}

func prune(ctx context.Context, g *gateway.Gateway, retainDays int, io IO) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if _, err := g.Prune(ctx, retainDays); err != nil {
			fmt.Fprintln(io.Stderr, "hatchyard: the audit log could not be pruned: "+err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func envInt(name string, fallback int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
