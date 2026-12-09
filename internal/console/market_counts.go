package console

import (
	"log/slog"
	"time"
)

// countInstallsOnce counts the installs that have stood for a day: done
// template installs, and apps made from a recipe. A team counts once per
// entry, so running it again changes nothing.
func (s *Server) countInstallsOnce(now time.Time) {
	cutoff := ts(now.Add(-24 * time.Hour))
	at := ts(now)
	for i, q := range []string{
		`INSERT OR IGNORE INTO market_installs (team_id, kind, name, counted_at)
			SELECT DISTINCT team_id, 'template', template, ? FROM template_installs WHERE state = 'done' AND created_at <= ?`,
		`INSERT OR IGNORE INTO market_installs (team_id, kind, name, counted_at)
			SELECT DISTINCT team_id, 'app', recipe, ? FROM stack_apps WHERE recipe != '' AND created_at <= ?`,
	} {
		if _, err := s.store.db.Exec(q, at, cutoff); err != nil {
			s.log.Error("marketplace install count failed", slog.Int("query", i), slog.Any("err", err))
		}
	}
}
