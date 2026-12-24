package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type storagePolicy struct {
	timescale   bool
	compression time.Duration
	retention   [3]time.Duration
}

var steps = [3]int64{60000, 300000, 3600000}

func (s *store) configureStorage(ctx context.Context, p storagePolicy) error {
	for _, d := range p.retention {
		if d <= 0 {
			return fmt.Errorf("rollup retention must be positive")
		}
	}
	if p.compression < 0 {
		return fmt.Errorf("compression age cannot be negative")
	}
	s.policy = p
	if !p.timescale {
		return nil
	}
	if !s.postgres {
		return fmt.Errorf("timescaledb requires db-driver postgres")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var installed bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname='timescaledb')").Scan(&installed); err != nil {
		return err
	}
	if !installed {
		return fmt.Errorf("enable the timescaledb extension in the target database first")
	}
	if _, err := tx.ExecContext(ctx, `CREATE OR REPLACE FUNCTION monitor_now_ms() RETURNS BIGINT LANGUAGE SQL STABLE AS $$ SELECT (extract(epoch FROM now())*1000)::BIGINT $$`); err != nil {
		return err
	}
	for _, name := range []string{"metrics_system", "metrics_resource"} {
		commands := []string{
			"SELECT create_hypertable('" + name + "','received_ms',chunk_time_interval=>86400000::bigint,if_not_exists=>true,migrate_data=>true)",
			"SELECT set_integer_now_func('" + name + "','monitor_now_ms',replace_if_exists=>true)",
		}
		if p.compression > 0 {
			commands = append(commands, "ALTER TABLE "+name+" SET (timescaledb.compress, timescaledb.compress_segmentby='host_id', timescaledb.compress_orderby='received_ms DESC')",
				fmt.Sprintf("SELECT add_compression_policy('%s',%d::bigint,if_not_exists=>true)", name, p.compression.Milliseconds()))
		}
		for _, q := range commands {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("configure %s: %w", name, err)
			}
		}
	}
	return tx.Commit()
}

type bucketKey struct {
	start, step int64
	window      float64
	metric      string
}
type observation struct {
	v  float64
	at int64
}
type bucket struct {
	Start  int64   `json:"received_ms"`
	Count  int     `json:"count"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"avg"`
	P95    float64 `json:"p95"`
	PeakAt int64   `json:"max_at_ms"`
}

func summarizeValues(v []observation) bucket {
	sort.Slice(v, func(i, j int) bool {
		if v[i].v == v[j].v {
			return v[i].at > v[j].at
		}
		return v[i].v < v[j].v
	})
	n := len(v)
	b := bucket{Count: n, Min: v[0].v, Max: v[n-1].v, PeakAt: v[n-1].at, P95: v[(95*n-1)/100].v}
	for _, x := range v {
		b.Mean += x.v / float64(n)
	}
	return b
}

// Recompute a dirty host-hour atomically from original values, never from
// averages of smaller buckets. Late backfills mark the hour dirty again.
func (s *store) aggregate(ctx context.Context, now time.Time) error {
	for {
		ok, err := s.aggregateHour(ctx, now.Truncate(time.Hour).UnixMilli())
		if err != nil || !ok {
			return err
		}
	}
}
func (s *store) aggregateHour(ctx context.Context, end int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var host string
	var hour int64
	q := "SELECT host_id,hour_ms FROM metric_dirty WHERE hour_ms<? ORDER BY hour_ms LIMIT 1"
	if s.postgres {
		q += " FOR UPDATE SKIP LOCKED"
	}
	err = tx.QueryRowContext(ctx, s.bind(q), end).Scan(&host, &hour)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := s.execTx(tx, ctx, "DELETE FROM metric_dirty WHERE host_id=? AND hour_ms=?", host, hour); err != nil {
		return false, err
	}
	groups := map[bucketKey][]observation{}
	add := func(ms, at int64, w float64, key string, n sql.NullFloat64) {
		if !n.Valid {
			return
		}
		for _, step := range steps {
			k := bucketKey{ms / step * step, step, w, key}
			groups[k] = append(groups[k], observation{n.Float64, at})
		}
	}
	const where = " WHERE host_id=? AND received_ms>=? AND received_ms<?"
	rows, err := tx.QueryContext(ctx, s.bind(`SELECT received_ms,window_ms,cpu_percent,memory_percent,swap_percent,commit_percent,pagefile_percent,iowait_percent,cpu_peak,COALESCE(cpu_peak_ms,received_ms),memory_peak FROM metrics_system`+where), host, hour, hour+3600000)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ms, peakAt int64
		var w float64
		var v [8]sql.NullFloat64
		if err := rows.Scan(&ms, &w, &v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &peakAt, &v[7]); err != nil {
			return false, err
		}
		for i, name := range []string{"cpu_percent", "memory_percent", "swap_percent", "commit_percent", "pagefile_percent", "iowait_percent", "cpu_peak", "memory_peak"} {
			at := ms
			if i == 6 {
				at = peakAt
			}
			add(ms, at, w, name, v[i])
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows, err = tx.QueryContext(ctx, s.bind("SELECT received_ms,window_ms,resource,cpu_percent,read_bytes,write_bytes,rx_bytes,tx_bytes,util_percent,busy_percent,rss_bytes,used_bytes,total_bytes FROM metrics_resource"+where+" AND resource NOT LIKE 'process/%'"), host, hour, hour+3600000)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ms int64
		var w float64
		var key string
		var v [10]sql.NullFloat64
		if err := rows.Scan(&ms, &w, &key, &v[0], &v[1], &v[2], &v[3], &v[4], &v[5], &v[6], &v[7], &v[8], &v[9]); err != nil {
			return false, err
		}
		for i, name := range []string{"cpu_percent", "read_bytes", "write_bytes", "rx_bytes", "tx_bytes", "util_percent", "busy_percent", "rss_bytes", "used_bytes", "total_bytes"} {
			add(ms, ms, w, key+":"+name, v[i])
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	var args []any
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		_, err := s.execTx(tx, ctx, `INSERT INTO metric_rollups(host_id,bucket_ms,step_ms,window_ms,metric,n,minimum,maximum,mean,p95,max_at_ms) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?,?,?),", len(args)/11), ",")+
			" ON CONFLICT(host_id,step_ms,window_ms,metric,bucket_ms) DO UPDATE SET n=excluded.n,minimum=excluded.minimum,maximum=excluded.maximum,mean=excluded.mean,p95=excluded.p95,max_at_ms=excluded.max_at_ms", args...)
		args = args[:0]
		return err
	}
	for k, obs := range groups {
		b := summarizeValues(obs)
		args = append(args, host, k.start, k.step, k.window, k.metric, b.Count, b.Min, b.Max, b.Mean, b.P95, b.PeakAt)
		if len(args) >= 11*80 {
			if err := flush(); err != nil {
				return false, err
			}
		}
	}
	if err := flush(); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (h *hub) rollups(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	step, e1 := time.ParseDuration(q.Get("step"))
	span, e2 := time.ParseDuration(q.Get("range"))
	window, e3 := strconv.ParseInt(q.Get("window_ms"), 10, 64)
	metric := q.Get("metric")
	if e1 != nil || e2 != nil || e3 != nil || window <= 0 || metric == "" || len(metric) > 1024 || span <= 0 || (step != time.Minute && step != 5*time.Minute && step != time.Hour) || span > 10000*step {
		writeError(w, 400, "specify metric, window_ms, step (1m/5m/1h) and range up to 10000 buckets")
		return
	}
	rows, err := h.store.query(r.Context(), `SELECT bucket_ms,n,minimum,maximum,mean,p95,max_at_ms FROM metric_rollups WHERE host_id=? AND step_ms=? AND window_ms=? AND metric=? AND bucket_ms>=? ORDER BY bucket_ms LIMIT 10000`, r.PathValue("id"), step.Milliseconds(), window, metric, time.Now().Add(-span).UnixMilli())
	if err != nil {
		storageError(w, err)
		return
	}
	defer rows.Close()
	out := []bucket{}
	for rows.Next() {
		var b bucket
		if err := rows.Scan(&b.Start, &b.Count, &b.Min, &b.Max, &b.Mean, &b.P95, &b.PeakAt); err != nil {
			storageError(w, err)
			return
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		storageError(w, err)
		return
	}
	writeJSON(w, 200, out)
}
