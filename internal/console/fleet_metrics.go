package console

// Server readings (server_metrics): each check-in's metrics block
// (gateway.CheckinMetrics) is kept as one raw row for metricsRawKeep and
// added into its hour's row, kept metricsHourKeep. The fleet pages read
// the newest raw row for the list and the rows of a window for the charts.
// PruneSessions, which runs hourly, drops the rows past their time.

import (
	"database/sql"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	// metricsRawKeep is how long raw readings are kept: the 24-hour charts
	// read them.
	metricsRawKeep = 48 * time.Hour
	// metricsHourKeep is how long hourly rows are kept: the 7-day charts
	// read them.
	metricsHourKeep = 30 * 24 * time.Hour

	metricsRaw  = 0
	metricsHour = 1
)

// metricRow is a raw reading (N 1) or the sums of an hour's.
type metricRow struct {
	At                   time.Time
	N, CPUN, DataN       int
	CPU, Mem, Load, Root float64
	Data                 float64
	Rx, Tx, Secs         int64
}

// avg is a sum over n readings; -1 when there were none.
func avg(sum float64, n int) float64 {
	if n <= 0 {
		return -1
	}
	return sum / float64(n)
}

func (m metricRow) cpu() float64  { return avg(m.CPU, m.CPUN) }
func (m metricRow) mem() float64  { return avg(m.Mem, m.N) }
func (m metricRow) load() float64 { return avg(m.Load, m.N) }
func (m metricRow) root() float64 { return avg(m.Root, m.N) }
func (m metricRow) data() float64 { return avg(m.Data, m.DataN) }

// recordMetrics keeps a reading sent at at with a check-in on install row
// row (the one the check-in named and whose key signed it).
func (s *Store) recordMetrics(row string, at time.Time, m *gateway.CheckinMetrics) error {
	r := metricRow{N: 1, Mem: m.MemPct, Load: m.Load1, Root: m.RootDiskPct, Rx: int64(m.RxBytes), Tx: int64(m.TxBytes), Secs: int64(m.IntervalS)}
	if m.CPUPct >= 0 {
		r.CPUN, r.CPU = 1, m.CPUPct
	}
	if m.DataDiskPct != nil {
		r.DataN, r.Data = 1, *m.DataDiskPct
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := func(res int, bucket int64) []any {
		return []any{row, res, bucket, r.N, r.CPUN, r.CPU, r.Mem, r.Load, r.Root, r.DataN, r.Data, r.Rx, r.Tx, r.Secs}
	}
	const cols = `INSERT INTO server_metrics (install_row, res, at, n, cpu_n, cpu, mem, load1, root_disk, data_n, data_disk, rx, tx, secs)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	res, err := tx.Exec(cols+` ON CONFLICT DO NOTHING`, args(metricsRaw, at.Unix())...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // the same second twice: kept once
	}
	hour := at.Truncate(time.Hour).Unix()
	if _, err := tx.Exec(cols+` ON CONFLICT (install_row, res, at) DO UPDATE SET
		n = n + excluded.n, cpu_n = cpu_n + excluded.cpu_n, cpu = cpu + excluded.cpu, mem = mem + excluded.mem,
		load1 = load1 + excluded.load1, root_disk = root_disk + excluded.root_disk, data_n = data_n + excluded.data_n,
		data_disk = data_disk + excluded.data_disk, rx = rx + excluded.rx, tx = tx + excluded.tx, secs = secs + excluded.secs`,
		args(metricsHour, hour)...); err != nil {
		return err
	}
	return tx.Commit()
}

// pruneMetrics drops raw readings past metricsRawKeep and hourly rows past
// metricsHourKeep.
func (s *Store) pruneMetrics(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM server_metrics WHERE (res = ? AND at < ?) OR (res = ? AND at < ?)`,
		metricsRaw, now.Add(-metricsRawKeep).Unix(), metricsHour, now.Add(-metricsHourKeep).Unix())
	return err
}

const metricCols = `at, n, cpu_n, cpu, mem, load1, root_disk, data_n, data_disk, rx, tx, secs`

func scanMetric(sc interface{ Scan(...any) error }) (metricRow, error) {
	var m metricRow
	var at int64
	err := sc.Scan(&at, &m.N, &m.CPUN, &m.CPU, &m.Mem, &m.Load, &m.Root, &m.DataN, &m.Data, &m.Rx, &m.Tx, &m.Secs)
	m.At = time.Unix(at, 0).UTC()
	return m, err
}

// latestMetric is the newest raw reading of a server, and false when it
// has sent none in metricsRawKeep.
func (s *Store) latestMetric(row string) (metricRow, bool, error) {
	m, err := scanMetric(s.db.QueryRow(`SELECT `+metricCols+` FROM server_metrics WHERE install_row = ? AND res = ? ORDER BY at DESC LIMIT 1`,
		row, metricsRaw))
	if err == sql.ErrNoRows {
		return metricRow{}, false, nil
	}
	return m, err == nil, err
}

// metricSeries is a server's rows of resolution res since since, oldest
// first.
func (s *Store) metricSeries(row string, res int, since time.Time) ([]metricRow, error) {
	rows, err := s.db.Query(`SELECT `+metricCols+` FROM server_metrics WHERE install_row = ? AND res = ? AND at >= ? ORDER BY at`,
		row, res, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []metricRow
	for rows.Next() {
		m, err := scanMetric(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
