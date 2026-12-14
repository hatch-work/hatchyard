package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// sha256Hex is the hex SHA-256 of s (how a key is handed to the gateway at start).
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// envOr returns the environment variable or the fallback.
func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// gatewayFlags are the flags every verb that talks to a running gateway takes.
type gatewayFlags struct {
	url     string
	keyFile string
}

func (f *gatewayFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.url, "gateway", envOr("HATCHYARD_GATEWAY", ""), "the gateway's URL (or HATCHYARD_GATEWAY)")
	fs.StringVar(&f.keyFile, "operator-key-file", envOr("HATCHYARD_OPERATOR_KEY_FILE", "/etc/hatchyard/operator.key"), "file holding the operator key (or HATCHYARD_OPERATOR_KEY_FILE); HATCHYARD_KEY overrides")
}

// client builds the API client, or explains what is missing in one sentence.
func (f *gatewayFlags) client() (*client.Client, error) {
	if f.url == "" {
		return nil, fmt.Errorf("tell me where the gateway is: --gateway https://yard.example.com or HATCHYARD_GATEWAY")
	}
	key := os.Getenv("HATCHYARD_KEY")
	if key == "" {
		raw, err := os.ReadFile(f.keyFile)
		if err != nil {
			return nil, fmt.Errorf("the operator key file %s could not be read (set --operator-key-file or HATCHYARD_KEY)", f.keyFile)
		}
		key = strings.TrimSpace(string(raw))
	}
	if key == "" {
		return nil, fmt.Errorf("the operator key is empty; set --operator-key-file or HATCHYARD_KEY")
	}
	return client.New(f.url, key, client.AsOperator()), nil
}

// newFlagSet makes a flag set that writes its usage to the command's stderr.
func newFlagSet(name string, io IO) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Stderr)
	return fs
}

// fail prints one sentence and returns exit code 1.
func fail(io IO, err error) int {
	fmt.Fprintln(io.Stderr, "hatchyard: "+err.Error())
	return 1
}

// table writes rows with aligned columns.
func table(w io.Writer, header []string, rows [][]string) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	tw.Flush()
}

// when formats a time for a table, or a dash when unset.
func when(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

// parseSince accepts a duration like 1h or 30m, or an RFC 3339 time.
func parseSince(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("--since must be a duration like 1h or 30m, or a time like 2026-01-31T12:00:00Z")
}
