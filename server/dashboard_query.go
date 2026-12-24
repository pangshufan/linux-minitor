package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"monitor/protocol"
)

type selection struct{ view, disk, network, service, process string }

func dashboardSelection(r *http.Request) (selection, bool) {
	q := r.URL.Query()
	f := selection{q.Get("view"), q.Get("disk"), q.Get("network"), q.Get("service"), q.Get("process_key")}
	if f.view == "" {
		return f, true
	}
	for prefix, v := range map[string]string{"disk/": f.disk, "net/": f.network, "service/": f.service, "process/": f.process} {
		if v != "" && (!strings.HasPrefix(v, prefix) || len(v) > 512 || strings.ContainsRune(v, 0)) {
			return f, false
		}
	}
	return f, f.view == "dashboard" || f.view == "system"
}

// Page the sample keys first. A device join must never change a page boundary.
func (s *store) dashboardPage(ctx context.Context, id string, since time.Time, window float64, until int64, limit, offset int, f selection) ([]historyPoint, error) {
	args := []any{id, since.UnixMilli(), until, limit, offset}
	query := `WITH page AS (SELECT host_id,run_id,sample_id,received_ms,collected_at,inventory_version FROM samples
 WHERE host_id=? AND received_ms>=? AND received_ms<=?
 ORDER BY received_ms DESC,collected_at DESC,run_id DESC,sample_id DESC LIMIT ? OFFSET ?)
 SELECT p.run_id,p.sample_id,p.received_ms,p.collected_at,p.inventory_version,
 m.window_ms,m.cpu_percent,m.memory_percent,m.swap_percent,m.commit_percent,m.pagefile_percent,
 m.iowait_percent,m.cpu_time_percent,m.cpu_utility_percent,m.extra,`
	if f.view == "system" {
		query += "NULL,NULL"
	} else {
		query += "r.resource,r.payload"
	}
	query += ` FROM page p LEFT JOIN metrics_system m ON m.host_id=p.host_id AND m.received_ms=p.received_ms AND m.run_id=p.run_id AND m.sample_id=p.sample_id AND `
	if window == 0 {
		query += "m.is_base=1"
	} else {
		query += "m.window_ms=?"
		args = append(args, window)
	}
	if f.view != "system" {
		query += ` LEFT JOIN metrics_resource r ON r.host_id=m.host_id AND r.received_ms=m.received_ms AND r.run_id=m.run_id AND r.sample_id=m.sample_id AND r.window_ms=m.window_ms
 AND (r.resource IN (?,?,?,?,'vm') OR r.resource LIKE 'gpu/%' OR r.resource LIKE 'mount/%')`
		args = append(args, f.disk, f.network, f.service, f.process)
	}
	query += " ORDER BY p.received_ms DESC,p.collected_at DESC,p.run_id DESC,p.sample_id DESC"
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]historyPoint, 0)
	var prev projectionKey
	var mounts []json.RawMessage
	finish := func() {
		if len(mounts) > 0 {
			out[len(out)-1].Filesystems, _ = json.Marshal(map[string]any{"mounts": mounts})
			mounts = nil
		}
	}
	for rows.Next() {
		var k projectionKey
		var p historyPoint
		var ms sql.NullFloat64
		var resource sql.NullString
		var extra, body []byte
		err := rows.Scan(&k.run, &k.id, &k.ms, &p.CollectedAt, &p.InventoryVersion, &ms, &p.CPU, &p.Memory, &p.Swap, &p.Commit, &p.PageFile, &p.IOWait, &p.CPUTime, &p.CPUUtility, &extra, &resource, &body)
		if err != nil {
			return nil, err
		}
		if !ms.Valid {
			// Old databases may have only raw samples. Close first for single-connection SQLite.
			rows.Close()
			return s.legacyDashboard(ctx, id, since, window, until, limit, offset, f)
		}
		if len(out) == 0 || prev != k {
			finish()
			var e historyPoint
			if err := readPayload(extra, &e); err != nil {
				return nil, err
			}
			p.WindowMS, p.ReceivedMS = ms.Float64, k.ms
			p.WindowStatus, p.ActualWindowMS, p.SamplingGaps = e.WindowStatus, e.ActualWindowMS, e.SamplingGaps
			p.CPUSelection, p.Peaks = e.CPUSelection, e.Peaks
			if f.view != "system" {
				p.GPUInfo = e.GPUInfo
				p.AveragesTruncated = e.AveragesTruncated
			}
			out = append(out, p)
			prev = k
		}
		if !resource.Valid {
			continue
		}
		a := &out[len(out)-1]
		key := resource.String
		var d resourceData
		if err := readPayload(body, &d); err != nil {
			return nil, err
		}
		if key == f.network && len(d.NetworkAverages) > 0 {
			a.NetworkAverages = map[string][]protocol.NetworkAverage{key: d.NetworkAverages}
		}
		if len(d.Rates) > 0 {
			if a.Rates == nil {
				a.Rates = map[string]map[string]float64{}
			}
			a.Rates[key] = d.Rates
		}
		if len(d.Gauges) > 0 {
			if a.Gauges == nil {
				a.Gauges = map[string]map[string]uint64{}
			}
			a.Gauges[key] = d.Gauges
		}
		if len(d.Peaks) > 0 {
			if a.Peaks == nil {
				a.Peaks = map[string]map[string]peakValue{}
			}
			a.Peaks[key] = d.Peaks
		}
		if len(d.Item) > 0 {
			switch {
			case strings.HasPrefix(key, "mount/"):
				mounts = append(mounts, d.Item)
			case key == f.service:
				a.Services, _ = json.Marshal([]json.RawMessage{d.Item})
			case key == f.process:
				a.Processes, _ = json.Marshal([]json.RawMessage{d.Item})
			}
		}
	}
	finish()
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}
func (s *store) legacyDashboard(ctx context.Context, id string, since time.Time, window float64, until int64, limit, offset int, f selection) ([]historyPoint, error) {
	points, err := s.historyPage(ctx, id, since, window, until, limit, offset, f.process)
	keep := func(k string) bool {
		return f.view != "system" && (k == f.disk || k == f.network || k == f.process || k == f.service || k == "vm" || strings.HasPrefix(k, "gpu/"))
	}
	for i := range points {
		p := &points[i]
		for k := range p.NetworkAverages {
			if f.view == "system" || k != f.network {
				delete(p.NetworkAverages, k)
			}
		}
		p.MemoryBytes = nil
		p.PageFiles = nil
		p.RateElapsedMS = nil
		p.RateIssues = nil
		p.ServiceStatus = nil
		for k := range p.Rates {
			if !keep(k) {
				delete(p.Rates, k)
			}
		}
		for k := range p.Peaks {
			if k != "system" && !keep(k) {
				delete(p.Peaks, k)
			}
		}
		if f.view == "system" {
			p.Gauges = nil
			p.GPUInfo = nil
			p.Services = nil
			p.Processes = nil
			p.Filesystems = nil
		} else {
			var services []json.RawMessage
			if json.Unmarshal(p.Services, &services) == nil {
				p.Services = nil
				for _, item := range services {
					var v struct{ Key string }
					if json.Unmarshal(item, &v) == nil && v.Key == f.service {
						p.Services, _ = json.Marshal([]json.RawMessage{item})
						break
					}
				}
			}
		}
	}
	return points, err
}
