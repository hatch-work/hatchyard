package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestCountConnections(t *testing.T) {
	var asked []string
	query := func(_ context.Context, instance string, cmd []string) (string, error) {
		asked = append(asked, instance)
		if instance == "mysql" {
			return "", cluster.ErrNoSharedInstance
		}
		if cmd[0] != "psql" {
			t.Errorf("postgres command %q", cmd)
		}
		return "max\t200\nhy0123456789abcdef0123456789\t25\npostgres\t1\n", nil
	}
	rep, err := countConnections(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(asked, ",") != "postgres,mysql" || len(rep.Instances) != 1 {
		t.Fatalf("asked %v, got %+v", asked, rep)
	}
	pg := rep.Instances[0]
	if pg.Instance != "postgres" || pg.Max != 200 || pg.Used != 26 || len(pg.Logins) != 2 || pg.Logins[0] != (gateway.LoginConnections{Login: "hy0123456789abcdef0123456789", Count: 25}) {
		t.Fatalf("postgres %+v", pg)
	}
	// An instance that is there but cannot be read: nothing is sent.
	broken := func(context.Context, string, []string) (string, error) {
		return "", errors.New("the pod is not running")
	}
	if _, err := countConnections(context.Background(), broken); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("%v", err)
	}
}

func TestAgentCountsConnectionsOnceAMinute(t *testing.T) {
	old := newConnsEnv
	t.Cleanup(func() { newConnsEnv = old })
	sent := 0
	newConnsEnv = func(string) (*connsEnv, error) {
		return &connsEnv{
			query: func(context.Context, string, []string) (string, error) { return "max\t151\nroot\t1\n", nil },
			send: func(_ context.Context, rep gateway.DataConnectionsReport) error {
				sent++
				if len(rep.Instances) != 2 {
					t.Errorf("report %+v", rep)
				}
				return nil
			},
		}, nil
	}
	a := &agent{dir: t.TempDir()}
	a.maybeCountConnections(context.Background())
	a.maybeCountConnections(context.Background())
	if sent != 1 {
		t.Fatalf("sent %d times within a minute", sent)
	}
	a.lastConns = time.Now().Add(-agentConnsEvery)
	a.maybeCountConnections(context.Background())
	if sent != 2 {
		t.Fatalf("sent %d times", sent)
	}
}
