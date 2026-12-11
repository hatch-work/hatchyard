package gateway

// The call archive. The gateway keeps tool call records in its database
// for audit.retain_days and shows the last audit.visible_days of them.
// When Prune removes rows older than retain_days it first writes what
// they say about usage to compressed files on the gateway's data volume,
// for later analysis of how the apps are used. The gateway never deletes
// the archive; a health problem tells the operator when it grows past
// 1 GiB.
//
// One file per UTC day of the records' time:
//
//	<ArchiveDir>/calls/2026/12/calls-2026-12-10.jsonl.gz
//
// gzip of one JSON object per line (archiveRecord). Only usage metadata
// is kept: the record id and time, the tool and its bundle, the kind of
// key and an HMAC of its name (never the name or the key), the outcome
// and its status word, the tool API's HTTP status, the duration, and the
// sizes of the arguments and the answer. Never the arguments, the
// answer, error text, trace ids, addresses or names.
//
// A day is archived only once it is wholly older than retain_days. Its
// file is written to a temporary file, synced and renamed into place
// before any row is deleted, so a crash never loses a row. When the file
// already exists (a sweep that stopped between the rename and the delete,
// or a row that came in late), its records are kept and only rows whose
// id it does not hold yet are added, so no record is written twice.

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// archiveWarnBytes is the archive size over which the health check
// reports a problem: 1 GiB.
var archiveWarnBytes int64 = 1 << 30

// archiveRecord is one line of an archive file.
type archiveRecord struct {
	ID     int64  `json:"id"`
	At     string `json:"at"`
	Tool   string `json:"tool"`
	Bundle string `json:"bundle,omitempty"`
	// KeyKind is the kind of key that made the call (model.KeyKind*):
	// member, operator, observer, agent, tool or setup; none for a
	// request refused before it had a key, unknown for a name the
	// gateway no longer knows.
	KeyKind string `json:"key_kind"`
	// KeyHash is HMAC-SHA256 of the key's name under the server's
	// archive key, in hex: the same name gives the same hash on one
	// server, and the name cannot be read back. Empty without a key.
	KeyHash string `json:"key_hash,omitempty"`
	// Outcome is ok, error, refused or running.
	Outcome string `json:"outcome"`
	// Status is the exact status word (model.Status*), such as
	// upstream_timeout or rate_limited: the kind of error, never its text.
	Status         string `json:"status"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	DurationMS     int64  `json:"duration_ms"`
	RequestBytes   int64  `json:"request_bytes"`
	ResponseBytes  int64  `json:"response_bytes"`
}

// archiveState is the archive's side of the health check.
type archiveState struct {
	mu sync.Mutex // one sweep at a time
	// failed is why the last sweep could not archive, or "".
	failMu sync.Mutex
	failed string
}

// ArchiveKeyFrom derives the archive's key name secret from the gateway's
// master key, so it needs no file of its own and stays the same as long
// as the master key does.
func ArchiveKeyFrom(masterKey []byte) []byte {
	m := hmac.New(sha256.New, masterKey)
	m.Write([]byte("hatchyard call archive: key names v1"))
	return m.Sum(nil)
}

// archiveCallsDir is the folder of the call archive's files.
func (g *Gateway) archiveCallsDir() string {
	return filepath.Join(g.opts.ArchiveDir, "calls")
}

// archivePath is the file of one UTC day (2006-01-02).
func (g *Gateway) archivePath(day string) string {
	return filepath.Join(g.archiveCallsDir(), day[:4], day[5:7], "calls-"+day+".jsonl.gz")
}

// keyHash is the archive's hash of a key name.
func (g *Gateway) keyHash(name string) string {
	if name == "" {
		return ""
	}
	m := hmac.New(sha256.New, g.opts.ArchiveKey)
	m.Write([]byte(name))
	return hex.EncodeToString(m.Sum(nil))
}

// archiveRecordOf is what the archive keeps of a row.
func (g *Gateway) archiveRecordOf(c store.ArchiveCall, kinds map[string]string) archiveRecord {
	kind := "none"
	if c.KeyName != "" {
		kind = kindOfName(kinds, c.KeyName)
		if kind == "" {
			kind = "unknown"
		}
	}
	outcome := model.ResultOf(c.Status)
	if outcome == model.ResultDenied {
		outcome = "refused"
	}
	return archiveRecord{
		ID: c.ID, At: c.At.UTC().Format(time.RFC3339Nano), Tool: c.Tool, Bundle: c.Bundle,
		KeyKind: kind, KeyHash: g.keyHash(c.KeyName), Outcome: outcome, Status: string(c.Status),
		UpstreamStatus: c.UpstreamStatus, DurationMS: c.DurationMS,
		RequestBytes: c.RequestBytes, ResponseBytes: c.ResponseBytes,
	}
}

// archiveBefore archives, then deletes, every audit row older than cut,
// the start of a UTC day, one day at a time, oldest first, and returns
// how many rows went. It stops at the first day it cannot archive: that
// day's rows, and every later one's, stay in the database.
func (g *Gateway) archiveBefore(ctx context.Context, cut time.Time) (int64, error) {
	g.archive.mu.Lock()
	defer g.archive.mu.Unlock()
	n, err := g.archiveDays(ctx, cut)
	g.archive.failMu.Lock()
	g.archive.failed = ""
	if err != nil {
		g.archive.failed = err.Error()
	}
	g.archive.failMu.Unlock()
	return n, err
}

func (g *Gateway) archiveDays(ctx context.Context, cut time.Time) (int64, error) {
	days, err := g.store.CallDaysBefore(cut.UTC().Format(time.DateOnly))
	if err != nil || len(days) == 0 {
		return 0, err
	}
	kinds, err := g.KeyKinds(ctx)
	if err != nil {
		return 0, fmt.Errorf("the key kinds could not be read: %w", err)
	}
	var total int64
	var notes []error
	for _, day := range days {
		if err := ctx.Err(); err != nil {
			return total, errors.Join(append(notes, err)...)
		}
		n, note, err := g.archiveDay(day, kinds)
		total += n
		if note != nil {
			notes = append(notes, note)
		}
		if err != nil {
			notes = append(notes, fmt.Errorf("the tool call records of %s could not be archived: %w", day, err))
			return total, errors.Join(notes...)
		}
	}
	return total, errors.Join(notes...)
}

// archiveDay writes one day's rows to its archive file, merged with what
// the file already holds, then deletes the rows written. note, when set,
// says the day's file could not be read and was set aside; the day is
// archived all the same.
func (g *Gateway) archiveDay(day string, kinds map[string]string) (n int64, note, err error) {
	maxID, note, err := g.writeArchiveDay(day, kinds)
	if err != nil || maxID == 0 {
		return 0, note, err
	}
	// Only now, with every row in a synced file, are the rows deleted.
	n, err = g.store.DeleteArchivedCalls(day, maxID)
	return n, note, err
}

// unreadableMark is in the name of an archive file set aside because it
// could not be read: calls-<day>.jsonl.gz.unreadable-<unix time>. The
// gateway never deletes one; while one is there, archive_failed stays.
const unreadableMark = ".unreadable-"

// setAside renames the unreadable archive file at path out of the way,
// keeping it, and returns the new name.
func (g *Gateway) setAside(path string) (string, error) {
	base := path + unreadableMark + strconv.FormatInt(g.now().Unix(), 10)
	aside := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(aside); errors.Is(err, fs.ErrNotExist) {
			break
		}
		aside = base + "-" + strconv.Itoa(i)
	}
	if err := os.Rename(path, aside); err != nil {
		return "", err
	}
	syncDir(filepath.Dir(path))
	return aside, nil
}

// writeArchiveDay writes one day's rows to its archive file, merged with
// what the file already holds, and returns the highest row id it holds
// (0 when the day has no rows). It deletes nothing. A file that cannot be
// read is set aside (never deleted) and a new one written; note says so.
func (g *Gateway) writeArchiveDay(day string, kinds map[string]string) (maxID int64, note, err error) {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return 0, nil, fmt.Errorf("%q is not a day", day)
	}
	path := g.archivePath(day)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, nil, err
	}
	if _, rerr := copyArchive(path, io.Discard); rerr != nil {
		aside, err := g.setAside(path)
		if err != nil {
			return 0, nil, fmt.Errorf("the archive file %s is not readable (%v) and could not be set aside: %w", path, rerr, err)
		}
		note = fmt.Errorf("the archive file %s was not readable (%v), so it was kept as %s and a new one written", path, rerr, aside)
	}
	// Temporary files left by a sweep that stopped part way.
	if old, _ := filepath.Glob(filepath.Join(dir, ".calls-"+day+"-*.tmp")); len(old) > 0 {
		for _, f := range old {
			os.Remove(f)
		}
	}
	tmp, err := os.CreateTemp(dir, ".calls-"+day+"-*.tmp")
	if err != nil {
		return 0, note, err
	}
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		return 0, note, err
	}
	zw := gzip.NewWriter(tmp)
	seen, err := copyArchive(path, zw)
	if err != nil {
		return 0, note, fmt.Errorf("the archive file %s is not readable, so nothing was added to it: %w", path, err)
	}
	enc := json.NewEncoder(zw)
	added := 0
	maxID, err = g.store.EachArchiveCall(day, func(c store.ArchiveCall) error {
		if seen[c.ID] {
			return nil
		}
		added++
		return enc.Encode(g.archiveRecordOf(c, kinds))
	})
	if err != nil {
		return 0, note, err
	}
	if added > 0 {
		if err := zw.Close(); err != nil {
			return 0, note, err
		}
		if err := tmp.Sync(); err != nil {
			return 0, note, err
		}
		if err := tmp.Close(); err != nil {
			return 0, note, err
		}
		if err := os.Rename(tmp.Name(), path); err != nil {
			return 0, note, err
		}
		done = true
		syncDir(dir)
	}
	return maxID, note, nil
}

// copyArchive copies the records of the archive file at path, if there
// is one, to w and returns their ids.
func copyArchive(path string, w io.Writer) (map[int64]bool, error) {
	seen := map[int64]bool{}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return seen, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(zr)
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); errors.Is(err, io.EOF) {
			return seen, nil
		} else if err != nil {
			return nil, err
		}
		var r struct {
			ID int64 `json:"id"`
		}
		if err := json.Unmarshal(raw, &r); err != nil || r.ID <= 0 {
			return nil, fmt.Errorf("a line has no record id")
		}
		if seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		if _, err := w.Write(append(raw, '\n')); err != nil {
			return nil, err
		}
	}
}

// syncDir makes a rename in dir durable where the system allows it.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not supported for folders on every system
		d.Close()
	}
}

// archiveSize is the size of every file in the archive, in bytes, and
// the files set aside because they could not be read.
func (g *Gateway) archiveSize() (total int64, aside []string, err error) {
	err = filepath.WalkDir(g.opts.ArchiveDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() && strings.Contains(d.Name(), unreadableMark) {
			aside = append(aside, path)
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, aside, err
}

// findArchiveProblems reports an archive over archiveWarnBytes, and a
// sweep that could not archive.
func (g *Gateway) findArchiveProblems(_ context.Context, _ time.Time, _ HealthCluster) (found []finding, unknown unknownSet) {
	if g.opts.ArchiveDir == "" {
		return nil, unknown
	}
	size, aside, err := g.archiveSize()
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		unknown.add("archive:size")
	case size > archiveWarnBytes:
		found = append(found, finding{base: "archive:size", kind: model.ProblemArchiveSize,
			detail: fmt.Sprintf("The tool call archive holds %.1f GiB, more than 1 GiB. The gateway never deletes it. It is in %s on the gateway's data volume (hatchyard-data). Copy the files you want to keep for analysis to other storage and delete them here, or give the volume more room.",
				float64(size)/(1<<30), g.archiveCallsDir())})
	}
	g.archive.failMu.Lock()
	failed := g.archive.failed
	g.archive.failMu.Unlock()
	switch {
	case failed != "":
		found = append(found, finding{base: "archive:failed", kind: model.ProblemArchiveFailed,
			detail: "Tool call records older than the days the gateway keeps could not all be moved to the archive as they should; any that could not stay in its database, which keeps growing. Check the free space and permissions of the gateway's data volume (hatchyard-data). " + capText(failed, 300)})
	case len(aside) > 0:
		found = append(found, finding{base: "archive:failed", kind: model.ProblemArchiveFailed,
			detail: fmt.Sprintf("%d archive file(s) could not be read and were set aside, such as %s; the gateway wrote new files for those days and never deletes these. Look at them, keep what can be saved, and move or delete them to clear this problem.", len(aside), aside[0])})
	}
	return found, unknown
}
