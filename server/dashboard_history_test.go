package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"monitor/protocol"
)

func TestDashboardHistorySelectsOneProcessAndIOWait(t *testing.T) {
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.hello(ctx, &protocol.Hello{HostId: "node", ReportIntervalMs: 1000}, now); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{
		"sample_id": 1, "collected_at": now.Format(time.RFC3339),
		"processes": map[string]any{"services": []any{map[string]any{"key": "service/app", "rss_sum_bytes": 100}},
			"items": []any{map[string]any{"key": "process/11/1", "pid": 11, "rss_bytes": 100}, map[string]any{"key": "process/12/1", "pid": 12}}},
		"windows": []any{map[string]any{"requested_ms": 1000, "elapsed_ms": 1000, "status": "ok", "sampling_gaps": 1, "rate_elapsed_ms": map[string]any{"disk/8:0/sda": 1100}, "rate_issues": map[string]any{"net/eth0": map[string]any{"_source": "identity_changed_or_unavailable"}}, "cpu_selection": map[string]any{"actual": "utility", "source": "pdh_processor_utility"}, "cpu_percent": map[string]any{"cpu": map[string]any{"busy": 25, "iowait": 4, "time_busy": 20, "utility": 25}},
			"rates": map[string]any{"disk/8:0/sda": map[string]any{"util_percent": 80, "avg_queue_depth": 2},
				"service/app": map[string]any{"cpu_percent": 50}, "process/11/1": map[string]any{"cpu_percent": 30}, "process/12/1": map[string]any{"cpu_percent": 20}}}},
	}
	body, _ := json.Marshal(m)
	if err := db.save(ctx, "node", "run", &protocol.Snapshot{MetricsJson: body}, now); err != nil {
		t.Fatal(err)
	}
	selected, err := db.history(ctx, "node", now.Add(-time.Hour), 1000, "process/11/1")
	if err != nil || len(selected) != 1 {
		t.Fatalf("history: %v %v", selected, err)
	}
	point := selected[0]
	if point.WindowStatus != "ok" || point.SamplingGaps != 1 || point.RateElapsedMS["disk/8:0/sda"] != 1100 || point.RateIssues["net/eth0"]["_source"] != "identity_changed_or_unavailable" {
		t.Fatalf("measurement quality metadata lost in history: %+v", point)
	}
	var processes []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(point.Processes, &processes); err != nil || len(processes) != 1 || processes[0].Key != "process/11/1" {
		t.Fatalf("wrong selected process: %s %v", point.Processes, err)
	}
	if point.IOWait == nil || *point.IOWait != 4 || point.Rates["disk/8:0/sda"]["util_percent"] != 80 {
		t.Fatalf("missing bottleneck metrics: %+v", point)
	}
	if point.CPUTime == nil || *point.CPUTime != 20 || point.CPUUtility == nil || *point.CPUUtility != 25 || !json.Valid(point.CPUSelection) {
		t.Fatalf("CPU method and comparison metrics lost in history: %+v", point)
	}
	if _, ok := point.Rates["process/12/1"]; ok {
		t.Fatal("unselected process rates must be omitted")
	}
	base, err := db.history(ctx, "node", now.Add(-time.Hour), 1000)
	if err != nil || len(base) != 1 || len(base[0].Processes) != 0 {
		t.Fatalf("default history must omit process detail: %+v %v", base, err)
	}
	if _, ok := base[0].Rates["process/11/1"]; ok {
		t.Fatal("default history should retain service aggregates instead of all process rate maps")
	}
}

func TestWindowsMemoryAndGPUHistory(t *testing.T) {
	ctx := context.Background()
	db, err := openStore(filepath.Join(t.TempDir(), "windows-history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	now := time.Now().UTC()
	if err = db.hello(ctx, &protocol.Hello{HostId: "windows", ReportIntervalMs: 1000}, now); err != nil {
		t.Fatal(err)
	}
	group := "gpu/windows/00000000-00001234/phys_0"
	m := map[string]any{"sample_id": 1, "collected_at": now,
		"memory_bytes": map[string]uint64{"total": 100, "used": 40, "commit_used": 150, "commit_limit": 200, "pagefile_used": 20, "pagefile_total": 100},
		"page_files":   []any{map[string]any{"name": "C:/pagefile.sys", "total_bytes": 100, "used_bytes": 20}},
		"gpu_info":     map[string]any{group: map[string]string{"source": "windows_pdh"}},
		"gauges":       map[string]any{group: map[string]uint64{"dedicated_used_bytes": 1234}, "process/10/20": map[string]uint64{"gpu_dedicated_used_bytes": 100}, "system": map[string]uint64{"unrelated": 1}},
		"windows":      []any{map[string]any{"requested_ms": 1000, "elapsed_ms": 1000, "status": "ok", "rates": map[string]any{group: map[string]float64{"busy_percent": 70}, "vm": map[string]float64{"pages_input": 4, "pages_output": 2}}}},
	}
	save := func() {
		data, _ := json.Marshal(m)
		if err := db.save(ctx, "windows", "run", &protocol.Snapshot{MetricsJson: data}, now); err != nil {
			t.Fatal(err)
		}
	}
	save()
	points, err := db.history(ctx, "windows", now.Add(-time.Minute), 1000)
	if err != nil || len(points) != 1 {
		t.Fatalf("history %v %v", points, err)
	}
	p := points[0]
	if p.Commit == nil || *p.Commit != 75 || p.PageFile == nil || *p.PageFile != 20 || p.Swap != nil || p.Gauges[group]["dedicated_used_bytes"] != 1234 || p.Rates[group]["busy_percent"] != 70 || !json.Valid(p.GPUInfo) || !json.Valid(p.PageFiles) {
		t.Fatalf("memory or GPU semantics lost: %+v", p)
	}
	if len(p.Gauges) != 1 {
		t.Fatalf("unselected process/system gauges leaked: %+v", p.Gauges)
	}
	selected, err := db.history(ctx, "windows", now.Add(-time.Minute), 1000, "process/10/20")
	if err != nil || selected[0].Gauges["process/10/20"]["gpu_dedicated_used_bytes"] != 100 {
		t.Fatalf("selected process GPU memory missing: %v %v", selected, err)
	}
	m["sample_id"] = 2
	m["memory_bytes"] = map[string]uint64{"commit_used": 100, "commit_limit": 200, "pagefile_used": 0, "pagefile_total": 0}
	save()
	points, err = db.history(ctx, "windows", now.Add(-time.Minute), 1000)
	if err != nil || len(points) != 2 || points[1].PageFile != nil {
		t.Fatalf("disabled pagefile must not produce false percentage: %v %v", points, err)
	}
}
