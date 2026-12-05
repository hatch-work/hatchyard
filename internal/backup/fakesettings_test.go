package backup

import (
	"context"
	"sync"
)

// resticArgs is a restic command's arguments after the binary and the
// global options every session passes.
func resticArgs(cmd []string) []string {
	args := cmd[1:]
	for len(args) > 1 && args[0] == "-o" {
		args = args[2:]
	}
	return args
}

func (c *fakeCluster) PauseSync(ctx context.Context, ns string) (func(context.Context) error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pauseErr != nil {
		return nil, c.pauseErr
	}
	c.scaled = append(c.scaled, "pause "+ns)
	return func(context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.scaled = append(c.scaled, "resume "+ns)
		return nil
	}, nil
}

// memSettings is a settings file in memory.
type memSettings struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memSettings) Read() (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data, nil
}

func (m *memSettings) Write(d map[string][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data = d
	return nil
}
