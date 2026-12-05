package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// BackupStatus is the stack's backup status as the agent last reported it
// (operator key).
func (c *Client) BackupStatus(ctx context.Context) (gateway.BackupStatus, error) {
	var st gateway.BackupStatus
	err := c.do(ctx, http.MethodGet, "/api/backups", nil, &st)
	return st, err
}

// ReportBackups sends the agent's backup status (agent key).
func (c *Client) ReportBackups(ctx context.Context, st gateway.BackupStatus) error {
	return c.do(ctx, http.MethodPost, "/api/backups/status", st, nil)
}

// PutBackupKey leaves the stack's repository key for the console to take
// once (agent key).
func (c *Client) PutBackupKey(ctx context.Context, k gateway.BackupKey) error {
	return c.do(ctx, http.MethodPut, "/api/backups/key", k, nil)
}

// TakeBackupKey takes the waiting repository key; the gateway's copy is
// gone after (operator key). ErrNotFound means none is waiting.
func (c *Client) TakeBackupKey(ctx context.Context) (gateway.BackupKey, error) {
	var k gateway.BackupKey
	err := c.do(ctx, http.MethodPost, "/api/backups/key/take", nil, &k)
	return k, err
}

// BackupDB streams an online copy of the gateway's database into w (agent
// key). It may take as long as the database is big, so it has its own
// time limit of an hour instead of the client's.
func (c *Client) BackupDB(ctx context.Context, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/api/backups/db", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	setTrace(req)
	h := *c.http
	h.Timeout = 0
	resp, err := h.Do(req)
	if err != nil {
		return fmt.Errorf("the gateway could not be reached: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the gateway could not copy its database (status %d)", resp.StatusCode)
	}
	if resp.ContentLength < 0 {
		return errors.New("the gateway did not say how long its database copy is, so a cut copy could not be told from a whole one")
	}
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		return fmt.Errorf("the gateway's database copy broke off: %w", err)
	}
	if n != resp.ContentLength {
		return fmt.Errorf("the gateway's database copy is %d bytes, not the %d it said", n, resp.ContentLength)
	}
	return nil
}
