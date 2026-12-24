package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"monitor/protocol"
)

// samples remains the idempotency ledger. Both projections include the time
// dimension in their keys so they can also be Timescale hypertables.
const projectionDDL = `
CREATE TABLE IF NOT EXISTS metrics_system (
 host_id TEXT NOT NULL, run_id TEXT NOT NULL, sample_id INTEGER NOT NULL, received_ms INTEGER NOT NULL,
 window_ms DOUBLE PRECISION NOT NULL, is_base INTEGER NOT NULL,
 cpu_percent DOUBLE PRECISION, memory_percent DOUBLE PRECISION, swap_percent DOUBLE PRECISION,
 commit_percent DOUBLE PRECISION, pagefile_percent DOUBLE PRECISION, iowait_percent DOUBLE PRECISION,
 cpu_time_percent DOUBLE PRECISION, cpu_utility_percent DOUBLE PRECISION,
 cpu_peak DOUBLE PRECISION, cpu_peak_ms INTEGER, memory_peak DOUBLE PRECISION,
 memory_used INTEGER, memory_total INTEGER, commit_used INTEGER, commit_limit INTEGER, pagefile_used INTEGER, pagefile_total INTEGER,
 extra BLOB NOT NULL, PRIMARY KEY(host_id,received_ms,run_id,sample_id,window_ms)
);
CREATE INDEX IF NOT EXISTS system_time ON metrics_system(received_ms);
CREATE INDEX IF NOT EXISTS system_window ON metrics_system(host_id,window_ms,received_ms);
CREATE TABLE IF NOT EXISTS metrics_resource (
 host_id TEXT NOT NULL, run_id TEXT NOT NULL, sample_id INTEGER NOT NULL, received_ms INTEGER NOT NULL,
 window_ms DOUBLE PRECISION NOT NULL, resource TEXT NOT NULL, cpu_percent DOUBLE PRECISION, read_bytes DOUBLE PRECISION,
 write_bytes DOUBLE PRECISION, rx_bytes DOUBLE PRECISION, tx_bytes DOUBLE PRECISION, util_percent DOUBLE PRECISION,
 busy_percent DOUBLE PRECISION, rss_bytes DOUBLE PRECISION, used_bytes DOUBLE PRECISION, total_bytes DOUBLE PRECISION,
 payload BLOB NOT NULL, PRIMARY KEY(host_id,received_ms,run_id,sample_id,window_ms,resource)
);
CREATE INDEX IF NOT EXISTS resource_time ON metrics_resource(received_ms);
CREATE INDEX IF NOT EXISTS resource_window ON metrics_resource(host_id,resource,window_ms,received_ms);
CREATE TABLE IF NOT EXISTS metric_rollups (
 host_id TEXT NOT NULL, bucket_ms INTEGER NOT NULL, step_ms INTEGER NOT NULL, window_ms DOUBLE PRECISION NOT NULL,
 metric TEXT NOT NULL, n INTEGER NOT NULL, minimum DOUBLE PRECISION NOT NULL, maximum DOUBLE PRECISION NOT NULL,
 mean DOUBLE PRECISION NOT NULL, p95 DOUBLE PRECISION NOT NULL, max_at_ms INTEGER NOT NULL,
 PRIMARY KEY(host_id,step_ms,window_ms,metric,bucket_ms)
);
CREATE INDEX IF NOT EXISTS rollup_time ON metric_rollups(step_ms,bucket_ms);
CREATE TABLE IF NOT EXISTS metric_dirty (host_id TEXT NOT NULL, hour_ms INTEGER NOT NULL, PRIMARY KEY(host_id,hour_ms));
`

type peakValue struct {
	Max   float64   `json:"max"`
	At    time.Time `json:"at"`
	Count int       `json:"count"`
}
type resourceData struct {
	NetworkAverages []protocol.NetworkAverage `json:"a,omitempty"`
	Rates           map[string]float64        `json:"r,omitempty"`
	Gauges          map[string]uint64         `json:"g,omitempty"`
	Peaks           map[string]peakValue      `json:"p,omitempty"`
	Item            json.RawMessage           `json:"i,omitempty"`
}
type projectionKey struct {
	host, run string
	id, ms    int64
}

func value[T any](m map[string]T, k string) any {
	if v, ok := m[k]; ok {
		return v
	}
	return nil
}

type projectedWindow struct {
	Requested float64                       `json:"requested_ms"`
	Status    string                        `json:"status"`
	Elapsed   float64                       `json:"elapsed_ms"`
	Gaps      int                           `json:"sampling_gaps"`
	Method    json.RawMessage               `json:"cpu_selection"`
	CPU       map[string]map[string]float64 `json:"cpu_percent"`
	Rates     map[string]map[string]float64 `json:"rates"`
}

func (s *store) project(ctx context.Context, tx *sql.Tx, k projectionKey, raw, fs []byte) error {
	var m struct {
		NetworkAverages   map[string][]protocol.NetworkAverage        `json:"network_averages"`
		AveragesTruncated bool                                        `json:"network_averages_truncated"`
		Memory            map[string]uint64                           `json:"memory_bytes"`
		Windows           []projectedWindow                           `json:"windows"`
		Processes         struct{ Services, Items []json.RawMessage } `json:"processes"`
		GPU               json.RawMessage                             `json:"gpu_info"`
		Gauges            map[string]map[string]uint64                `json:"gauges"`
		Peaks             map[string]map[string]peakValue             `json:"peaks"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	var filesystem struct{ Mounts []json.RawMessage }
	if len(fs) > 0 {
		if err := json.Unmarshal(fs, &filesystem); err != nil {
			return err
		}
	}
	items := map[string]json.RawMessage{}
	for _, group := range [][]json.RawMessage{m.Processes.Services, m.Processes.Items, filesystem.Mounts} {
		for _, item := range group {
			var info struct {
				Key, Target string
				ID          string `json:"mount_id"`
			}
			if err := json.Unmarshal(item, &info); err != nil {
				return err
			}
			if info.Target != "" {
				info.Key = "mount/" + info.ID + "/" + info.Target
			}
			if info.Key != "" {
				items[info.Key] = item
			}
		}
	}
	if len(m.Windows) == 0 {
		m.Windows = append(m.Windows, projectedWindow{})
	}
	for i, w := range m.Windows {
		cpu := w.CPU["cpu"]
		base := 0
		var cpuPeak, peakAt, memPeak any
		extra := historyPoint{AveragesTruncated: m.AveragesTruncated, WindowStatus: w.Status, ActualWindowMS: w.Elapsed, SamplingGaps: w.Gaps, CPUSelection: w.Method, GPUInfo: m.GPU}
		if i == 0 {
			base = 1
			if p, ok := m.Peaks["system"]["cpu_percent"]; ok {
				cpuPeak = p.Max
				peakAt = p.At.UnixMilli()
			}
			if p, ok := m.Peaks["system"]["memory_percent"]; ok {
				memPeak = p.Max
			}
			if m.Peaks["system"] != nil {
				extra.Peaks = map[string]map[string]peakValue{"system": m.Peaks["system"]}
			}
		}
		b, err := json.Marshal(extra)
		if err != nil {
			return err
		}
		mem := m.Memory
		res, err := s.execTx(tx, ctx, `INSERT INTO metrics_system
 (host_id,run_id,sample_id,received_ms,window_ms,is_base,cpu_percent,memory_percent,swap_percent,commit_percent,pagefile_percent,iowait_percent,cpu_time_percent,cpu_utility_percent,cpu_peak,cpu_peak_ms,memory_peak,memory_used,memory_total,commit_used,commit_limit,pagefile_used,pagefile_total,extra)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
			k.host, k.run, k.id, k.ms, w.Requested, base, value(cpu, "busy"), utilization(mem, "used", "total"), utilization(mem, "swap_used", "swap_total"), utilization(mem, "commit_used", "commit_limit"), utilization(mem, "pagefile_used", "pagefile_total"), value(cpu, "iowait"), value(cpu, "time_busy"), value(cpu, "utility"), cpuPeak, peakAt, memPeak, value(mem, "used"), value(mem, "total"), value(mem, "commit_used"), value(mem, "commit_limit"), value(mem, "pagefile_used"), value(mem, "pagefile_total"), packPayload(b))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			continue
		}
		keys := map[string]bool{}
		for key, segments := range m.NetworkAverages {
			if strings.HasPrefix(key, "net/") && len(segments) > 0 {
				keys[key] = true
			}
		}
		for key := range w.Rates {
			keys[key] = true
		}
		for key := range items {
			keys[key] = true
		}
		for key := range m.Gauges {
			if strings.HasPrefix(key, "gpu/") || strings.HasPrefix(key, "process/") {
				keys[key] = true
			}
		}
		if base == 1 {
			for key := range m.Peaks {
				if key != "system" {
					keys[key] = true
				}
			}
		}
		var args []any
		flush := func() error {
			if len(args) == 0 {
				return nil
			}
			q := "INSERT INTO metrics_resource (host_id,run_id,sample_id,received_ms,window_ms,resource,cpu_percent,read_bytes,write_bytes,rx_bytes,tx_bytes,util_percent,busy_percent,rss_bytes,used_bytes,total_bytes,payload) VALUES " + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?),", len(args)/17), ",")
			_, err := s.execTx(tx, ctx, q, args...)
			args = args[:0]
			return err
		}
		for key := range keys {
			r := w.Rates[key]
			d := resourceData{Rates: r, Gauges: m.Gauges[key], Item: items[key]}
			if base == 1 {
				d.Peaks = m.Peaks[key]
				d.NetworkAverages = m.NetworkAverages[key]
			} else {
				for _, avg := range m.NetworkAverages[key] {
					if avg.WindowMS == w.Requested {
						d.NetworkAverages = append(d.NetworkAverages, avg)
					}
				}
			}
			var fields struct {
				RSS      *float64           `json:"rss_bytes"`
				Sum      *float64           `json:"rss_sum_bytes"`
				WS       *float64           `json:"working_set_bytes"`
				Capacity map[string]float64 `json:"capacity"`
			}
			if d.Item != nil {
				if err := json.Unmarshal(d.Item, &fields); err != nil {
					return err
				}
			}
			if fields.RSS == nil {
				fields.RSS = fields.Sum
			}
			if fields.RSS == nil {
				fields.RSS = fields.WS
			}
			blob, err := json.Marshal(d)
			if err != nil {
				return err
			}
			args = append(args, k.host, k.run, k.id, k.ms, w.Requested, key, value(r, "cpu_percent"), value(r, "read_bytes"), value(r, "write_bytes"), value(r, "rx_bytes"), value(r, "tx_bytes"), value(r, "util_percent"), value(r, "busy_percent"), fields.RSS, value(fields.Capacity, "used_bytes"), value(fields.Capacity, "total_bytes"), packPayload(blob))
			if len(args) >= 17*50 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if err := flush(); err != nil {
			return err
		}
	}
	_, err := s.execTx(tx, ctx, "INSERT INTO metric_dirty(host_id,hour_ms) VALUES (?,?) ON CONFLICT DO NOTHING", k.host, k.ms/3600000*3600000)
	return err
}

// Backfill in bounded transactions. Progress is the existence of the base row,
// which is committed with all its windows and devices.
func (s *store) migrateHistory(ctx context.Context) (int, error) {
	total := 0
	var cursor int64
	for {
		n, err := s.migrateBatch(ctx, &cursor)
		if err != nil || n == 0 {
			return total, err
		}
		total += n
	}
}
func (s *store) migrateBatch(ctx context.Context, cursor *int64) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	q := `SELECT s.host_id,s.run_id,s.sample_id,s.received_ms,s.metrics,s.filesystems FROM samples s
 WHERE s.received_ms>=? AND NOT EXISTS (SELECT 1 FROM metrics_system m WHERE m.host_id=s.host_id AND m.received_ms=s.received_ms AND m.run_id=s.run_id AND m.sample_id=s.sample_id AND m.is_base=1)
 ORDER BY s.received_ms LIMIT 64`
	if s.postgres {
		q += " FOR UPDATE OF s"
	}
	rows, err := tx.QueryContext(ctx, s.bind(q), *cursor)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type entry struct {
		k       projectionKey
		raw, fs []byte
	}
	var batch []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.k.host, &e.k.run, &e.k.id, &e.k.ms, &e.raw, &e.fs); err != nil {
			return 0, err
		}
		batch = append(batch, e)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, e := range batch {
		if err := s.project(ctx, tx, e.k, e.raw, e.fs); err != nil {
			return 0, fmt.Errorf("migrate %v: %w", e.k, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(batch) > 0 {
		*cursor = batch[len(batch)-1].k.ms
	}
	return len(batch), nil
}
