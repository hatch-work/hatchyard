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
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/console"
)

func init() {
	Register(Command{Name: "console", Summary: "Run the hosted web console", Run: runConsole})
}

func runConsole(args []string, io IO) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runConsoleContext(ctx, args, io)
}

// consoleListen is the address to listen on: PORT (set by container hosts)
// wins over HATCHYARD_CONSOLE_LISTEN, which defaults to :8080.
func consoleListen() string {
	if port := os.Getenv("PORT"); port != "" {
		return ":" + port
	}
	return envOr("HATCHYARD_CONSOLE_LISTEN", ":8080")
}

// runConsoleContext is console with a caller-controlled lifetime (tests).
// Configuration comes from the environment, so a container host can set it.
func runConsoleContext(ctx context.Context, args []string, io IO) int {
	fs := newFlagSet("console", io)
	fs.Usage = func() {
		fmt.Fprint(io.Stderr, `Usage: hatchyard console

Runs the hosted web console. It is configured by environment variables:
  HATCHYARD_CONSOLE_PUBLIC_URL         the console's https address (required)
  HATCHYARD_CONSOLE_LISTEN             address to listen on (default :8080; PORT wins)
  HATCHYARD_CONSOLE_DB                 SQLite file (default /var/lib/hatchyard/console.db)
  HATCHYARD_CONSOLE_MASTER_KEY_FILE    master key file, created if missing (default next to the database)
  HATCHYARD_CONSOLE_ADMIN_EMAIL        the first admin's email; a setup token is printed once
  HATCHYARD_CONSOLE_TRUST_PROXY        1 to take the client address from X-Forwarded-For's first hop;
                                       set it only when your container host's proxy sets that header
`)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail(io, fmt.Errorf("console takes no arguments; it is configured by HATCHYARD_CONSOLE_* environment variables"))
	}
	publicURL := os.Getenv("HATCHYARD_CONSOLE_PUBLIC_URL")
	if publicURL == "" {
		return fail(io, errors.New("set HATCHYARD_CONSOLE_PUBLIC_URL to the console's https address, such as https://console.example.com"))
	}
	dbPath := envOr("HATCHYARD_CONSOLE_DB", "/var/lib/hatchyard/console.db")
	keyFile := envOr("HATCHYARD_CONSOLE_MASTER_KEY_FILE", filepath.Join(filepath.Dir(dbPath), "console-master.key"))
	// Check the configuration before touching the volume.
	if err := console.CheckPublicURL(publicURL); err != nil {
		return fail(io, err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return fail(io, fmt.Errorf("the database folder could not be created: %v", err))
	}
	masterKey, err := console.LoadMasterKey(keyFile)
	if err != nil {
		return fail(io, err)
	}
	sealer, err := console.NewSealer(masterKey)
	if err != nil {
		return fail(io, err)
	}
	st, err := console.OpenStore(dbPath)
	if err != nil {
		return fail(io, fmt.Errorf("the console database could not be opened: %v", err))
	}
	defer st.Close()
	srv, err := console.New(console.Config{
		Store:      st,
		Sealer:     sealer,
		PublicURL:  publicURL,
		AdminEmail: os.Getenv("HATCHYARD_CONSOLE_ADMIN_EMAIL"),
		TrustProxy: os.Getenv("HATCHYARD_CONSOLE_TRUST_PROXY") == "1",
		Log:        io.Stderr,
	})
	if err != nil {
		return fail(io, err)
	}
	if err := srv.PrepareSetup(); err != nil {
		return fail(io, fmt.Errorf("first-admin setup could not be prepared: %v", err))
	}

	listen := consoleListen()
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fail(io, fmt.Errorf("could not listen on %s: %v", listen, err))
	}
	hs := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Fprintf(io.Stderr, "hatchyard console listening on %s\n", ln.Addr())
	go pruneSessions(ctx, srv, io)
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		hs.Shutdown(shutdownCtx)
		return 0
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return 0
		}
		return fail(io, err)
	}
}

func pruneSessions(ctx context.Context, srv *console.Server, io IO) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := srv.PruneSessions(); err != nil {
			fmt.Fprintln(io.Stderr, "hatchyard console: expired sessions could not be removed: "+err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
