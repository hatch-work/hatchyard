package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// MaxBuildLog is the most of a build's log the store keeps: the end of it.
const MaxBuildLog = 256 << 10

// ErrBuildOpen is an open (queued or running) build of the same
// repository, component and commit. InsertBuild returns its id with it.
var ErrBuildOpen = errors.New("that commit is already queued or building")

const buildColumns = `id, repo, commit_sha, ref, component, dockerfile, context_dir, planned, image, app, trigger,
	requested_by, state, phase, job, attempts, digest, message, cancel, created_at, started_at, finished_at, updated_at, request_id`

func scanBuild(row interface{ Scan(...any) error }) (model.Build, error) {
	var b model.Build
	var planned, cancel int
	var created, started, finished, updated sql.NullString
	err := row.Scan(&b.ID, &b.Repo, &b.Commit, &b.Ref, &b.Component, &b.Dockerfile, &b.Context, &planned, &b.Image, &b.App, &b.Trigger,
		&b.RequestedBy, &b.State, &b.Phase, &b.Job, &b.Attempts, &b.Digest, &b.Message, &cancel, &created, &started, &finished, &updated, &b.RequestID)
	if err != nil {
		return b, err
	}
	b.Planned, b.CancelRequested = planned == 1, cancel == 1
	b.CreatedAt, b.StartedAt, b.FinishedAt, b.UpdatedAt = parseTime(created), parseTime(started), parseTime(finished), parseTime(updated)
	return b, nil
}

// InsertBuild queues b and returns its id. When the same repository,
// component and commit is already queued or building, it returns that
// build's id and ErrBuildOpen.
func (s *Store) InsertBuild(b model.Build) (int64, error) {
	at := now()
	res, err := s.db.Exec(`INSERT INTO builds (repo, commit_sha, ref, component, dockerfile, context_dir, planned, image, app, trigger,
		requested_by, state, message, created_at, updated_at, request_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.Repo, b.Commit, b.Ref, b.Component, b.Dockerfile, b.Context, boolInt(b.Planned), b.Image, b.App, b.Trigger,
		b.RequestedBy, model.BuildQueued, b.Message, at, at, b.RequestID)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: builds.") {
		var id int64
		if qerr := s.db.QueryRow(`SELECT id FROM builds WHERE repo = ? AND component = ? AND commit_sha = ? AND state IN ('queued', 'running')`,
			b.Repo, b.Component, b.Commit).Scan(&id); qerr != nil {
			return 0, ErrBuildOpen
		}
		return id, ErrBuildOpen
	}
	if err != nil {
		return 0, fmt.Errorf("queue build: %w", err)
	}
	return res.LastInsertId()
}

// GetBuild returns one build, without its log.
func (s *Store) GetBuild(id int64) (model.Build, error) {
	b, err := scanBuild(s.db.QueryRow(`SELECT `+buildColumns+` FROM builds WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// BuildLog returns a build's stored log.
func (s *Store) BuildLog(id int64) (string, error) {
	var log string
	err := s.db.QueryRow(`SELECT log FROM builds WHERE id = ?`, id).Scan(&log)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return log, err
}

func (s *Store) listBuilds(query string, args ...any) ([]model.Build, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Build
	for rows.Next() {
		b, err := scanBuild(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ListBuilds returns the newest builds first, of one repository or, with
// repo "", of all; at most limit.
func (s *Store) ListBuilds(repo string, limit int) ([]model.Build, error) {
	if repo == "" {
		return s.listBuilds(`SELECT `+buildColumns+` FROM builds ORDER BY id DESC LIMIT ?`, limit)
	}
	return s.listBuilds(`SELECT `+buildColumns+` FROM builds WHERE repo = ? ORDER BY id DESC LIMIT ?`, repo, limit)
}

// BuildsForCommit returns every build of one commit of a repository,
// oldest first.
func (s *Store) BuildsForCommit(repo, commit string) ([]model.Build, error) {
	return s.listBuilds(`SELECT `+buildColumns+` FROM builds WHERE repo = ? AND commit_sha = ? ORDER BY id`, repo, commit)
}

// BuildsInState returns the builds in one state, oldest first.
func (s *Store) BuildsInState(state string) ([]model.Build, error) {
	return s.listBuilds(`SELECT `+buildColumns+` FROM builds WHERE state = ? ORDER BY id`, state)
}

// CountBuilds is how many builds a repository has ever had.
func (s *Store) CountBuilds(repo string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM builds WHERE repo = ?`, repo).Scan(&n)
	return n, err
}

// ClaimBuild moves the oldest queued build to running and returns it, or
// false when none is queued.
func (s *Store) ClaimBuild() (model.Build, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.Build{}, false, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM builds WHERE state = 'queued' ORDER BY id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Build{}, false, nil
	}
	if err != nil {
		return model.Build{}, false, err
	}
	at := now()
	if _, err := tx.Exec(`UPDATE builds SET state = 'running', started_at = ?, updated_at = ? WHERE id = ? AND state = 'queued'`, at, at, id); err != nil {
		return model.Build{}, false, err
	}
	b, err := scanBuild(tx.QueryRow(`SELECT `+buildColumns+` FROM builds WHERE id = ?`, id))
	if err != nil {
		return model.Build{}, false, err
	}
	return b, true, tx.Commit()
}

// PlanBuild records what the plan phase found: the component, Dockerfile,
// context, image and application. It returns ErrBuildOpen when another
// open build has the same repository, component and commit.
func (s *Store) PlanBuild(id int64, component, dockerfile, contextDir, image, app string) error {
	_, err := s.db.Exec(`UPDATE builds SET component = ?, dockerfile = ?, context_dir = ?, image = ?, app = ?, planned = 1, updated_at = ?
		WHERE id = ? AND state = 'running'`, component, dockerfile, contextDir, image, app, now(), id)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: builds.") {
		return ErrBuildOpen
	}
	return err
}

// SetBuildPhase records the phase a running build is in and its Job; with
// newJob, one more attempt is counted.
func (s *Store) SetBuildPhase(id int64, phase, job string, newJob bool) error {
	_, err := s.db.Exec(`UPDATE builds SET phase = ?, job = ?, attempts = attempts + ?, updated_at = ? WHERE id = ? AND state = 'running'`,
		phase, job, boolInt(newJob), now(), id)
	return err
}

// SetBuildDigest records the pushed image's digest.
func (s *Store) SetBuildDigest(id int64, digest string) error {
	_, err := s.db.Exec(`UPDATE builds SET digest = ?, updated_at = ? WHERE id = ?`, digest, now(), id)
	return err
}

// SetBuildMessage records what a running build is doing.
func (s *Store) SetBuildMessage(id int64, message string) error {
	_, err := s.db.Exec(`UPDATE builds SET message = ?, updated_at = ? WHERE id = ?`, message, now(), id)
	return err
}

// SetBuildLog replaces a build's stored log, keeping its last MaxBuildLog
// bytes, from the start of a line.
func (s *Store) SetBuildLog(id int64, log string) error {
	_, err := s.db.Exec(`UPDATE builds SET log = ?, updated_at = ? WHERE id = ?`, TailLog(log, MaxBuildLog), now(), id)
	return err
}

// TailLog is the end of log, at most max bytes, cut at a line start and
// marked when cut.
func TailLog(log string, max int) string {
	if len(log) <= max {
		return log
	}
	const mark = "[the start of the log is cut]\n"
	cut := log[len(log)-max+len(mark):]
	if i := strings.IndexByte(cut, '\n'); i >= 0 && i < len(cut)-1 {
		cut = cut[i+1:]
	}
	return mark + strings.ToValidUTF8(cut, "")
}

// FinishBuild ends a build that has not ended: state is succeeded, failed
// or cancelled. It reports whether this call ended it.
func (s *Store) FinishBuild(id int64, state, message string) (bool, error) {
	switch state {
	case model.BuildSucceeded, model.BuildFailed, model.BuildCancelled:
	default:
		return false, fmt.Errorf("%q is not a final build state", state)
	}
	at := now()
	res, err := s.db.Exec(`UPDATE builds SET state = ?, message = ?, finished_at = ?, updated_at = ? WHERE id = ? AND state IN ('queued', 'running')`,
		state, message, at, at, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// CancelBuild cancels a queued build at once, and asks a running one to
// stop (its worker sees CancelRequested). It returns the build as it is
// after the call; a build that has ended is left as it is. The changes
// and the read are one transaction: the worker of a running build cannot
// end it in between, so a running build is returned as running.
func (s *Store) CancelBuild(id int64, message string) (model.Build, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.Build{}, err
	}
	defer tx.Rollback()
	at := now()
	if _, err := tx.Exec(`UPDATE builds SET state = 'cancelled', message = ?, finished_at = ?, updated_at = ? WHERE id = ? AND state = 'queued'`,
		message, at, at, id); err != nil {
		return model.Build{}, err
	}
	if _, err := tx.Exec(`UPDATE builds SET cancel = 1, message = ?, updated_at = ? WHERE id = ? AND state = 'running'`, message, at, id); err != nil {
		return model.Build{}, err
	}
	b, err := scanBuild(tx.QueryRow(`SELECT `+buildColumns+` FROM builds WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	if err != nil {
		return model.Build{}, err
	}
	return b, tx.Commit()
}

// PruneBuilds deletes ended builds beyond the newest keep, and returns how
// many it deleted. Open builds are never deleted.
func (s *Store) PruneBuilds(keep int) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM builds WHERE state IN ('succeeded', 'failed', 'cancelled') AND id NOT IN
		(SELECT id FROM builds WHERE state IN ('succeeded', 'failed', 'cancelled') ORDER BY id DESC LIMIT ?)`, keep)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
