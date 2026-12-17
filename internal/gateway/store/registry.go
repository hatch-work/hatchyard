package store

import (
	"cmp"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The image cleanup's records (gateway/imagegc.go).

// RegistryImage is what the store knows of one image in the registry.
type RegistryImage struct {
	FirstSeen time.Time
	// Created is the image's own creation time; zero until read.
	Created time.Time
}

// RegistrySeen records images (repository@digest) seen in the registry
// now, keeping the first time each was seen, and with prune forgets images
// not among them (a look at the whole registry). It answers what it knows
// of each of images.
func (s *Store) RegistrySeen(images []string, now time.Time, prune bool) (map[string]RegistryImage, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	at := fmtTime(now)
	for _, im := range images {
		if _, err := tx.Exec(`INSERT INTO registry_seen (image, first_seen) VALUES (?, ?) ON CONFLICT DO NOTHING`, im, at); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(`SELECT image, first_seen, created FROM registry_seen`)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, im := range images {
		want[im] = true
	}
	out := map[string]RegistryImage{}
	var gone []string
	for rows.Next() {
		var im, first, created string
		if err := rows.Scan(&im, &first, &created); err != nil {
			rows.Close()
			return nil, err
		}
		if !want[im] {
			gone = append(gone, im)
			continue
		}
		var r RegistryImage
		r.FirstSeen, _ = time.Parse(timeLayout, first)
		if created != "" {
			r.Created, _ = time.Parse(timeLayout, created)
		}
		out[im] = r
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if prune {
		for _, im := range gone {
			if _, err := tx.Exec(`DELETE FROM registry_seen WHERE image = ?`, im); err != nil {
				return nil, err
			}
		}
	}
	return out, tx.Commit()
}

// SetRegistryCreated records an image's own creation time.
func (s *Store) SetRegistryCreated(image string, created time.Time) error {
	_, err := s.db.Exec(`UPDATE registry_seen SET created = ? WHERE image = ?`, fmtTime(created), image)
	return err
}

// RegistryPurge is an app removed with its data, for the image cleanup.
type RegistryPurge struct {
	AppID string
	At    time.Time
	// Done is when its repositories were last cleaned; zero until then.
	Done time.Time
}

// AddRegistryPurge records that app was removed with its data.
func (s *Store) AddRegistryPurge(app string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO registry_purges (app_id, at, done_at) VALUES (?, ?, '') ON CONFLICT (app_id) DO UPDATE SET at = excluded.at, done_at = ''`, app, fmtTime(at))
	return err
}

// SetRegistryPurgeDone records that app's repositories were cleaned.
func (s *Store) SetRegistryPurgeDone(app string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE registry_purges SET done_at = ? WHERE app_id = ?`, fmtTime(at), app)
	return err
}

// RegistryPurges lists the apps removed with their data.
func (s *Store) RegistryPurges() ([]RegistryPurge, error) {
	rows, err := s.db.Query(`SELECT app_id, at, done_at FROM registry_purges ORDER BY at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RegistryPurge
	for rows.Next() {
		var p RegistryPurge
		var at, done string
		if err := rows.Scan(&p.AppID, &at, &done); err != nil {
			return nil, err
		}
		p.At, _ = time.Parse(timeLayout, at)
		if done != "" {
			p.Done, _ = time.Parse(timeLayout, done)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AllReleases are every release recorded, newest first (by time, then
// by change).
func (s *Store) AllReleases() ([]model.ReleaseRecord, error) {
	out, err := s.releases(``)
	slices.SortStableFunc(out, func(a, b model.ReleaseRecord) int {
		return cmp.Or(b.At.Compare(a.At), cmp.Compare(b.Change, a.Change))
	})
	return out, err
}
