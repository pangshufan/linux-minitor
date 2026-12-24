package main

import (
	"context"
	"encoding/json"
	"fmt"
	"monitor/protocol"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjections(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	checkProjection(t, s)
}
func checkProjection(t *testing.T, s *store) {
	t.Helper()
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	if err := s.hello(ctx, &protocol.Hello{HostId: "project", ReportIntervalMs: 30000}, start); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		at := start.Add(time.Duration(i) * time.Second)
		payload := []byte(fmt.Sprintf(`{"sample_id":%d,"collected_at":%q,"memory_bytes":{"total":100,"used":30,"commit_used":1,"commit_limit":4},"windows":[{"requested_ms":1000,"status":"ok","cpu_percent":{"cpu":{"busy":%d}},"rates":{"net/a":{"rx_bytes":7},"net/b":{"rx_bytes":9},"process/1":{"cpu_percent":4},"disk/1":{"util_percent":11}}},{"requested_ms":30000,"cpu_percent":{"cpu":{"busy":5}}}],"processes":{"items":[{"key":"process/1","rss_bytes":10}]},"network_averages":{"net/a":[{"window_ms":5000,"elapsed_ms":5000,"rx_bytes":0,"tx_bytes":100},{"window_ms":30000,"elapsed_ms":30000,"rx_bytes":12}],"net/b":[{"window_ms":5000,"rx_bytes":9}]},"peaks":{"system":{"cpu_percent":{"max":95,"at":%q,"count":29}}}}`, i, at.Format(time.RFC3339), 10*i, at.Format(time.RFC3339)))
		if err := s.save(ctx, "project", "run", &protocol.Snapshot{MetricsJson: payload, FilesystemsJson: []byte(`{"mounts":[{"target":"/","capacity":{"used_bytes":1,"total_bytes":4}}]}`)}, at); err != nil {
			t.Fatal(err)
		}
	}
	page := func(f selection, w float64) []historyPoint {
		p, err := s.dashboardPage(ctx, "project", start, w, start.Add(time.Hour).UnixMilli(), 120, 0, f)
		if err != nil || len(p) != 3 {
			t.Fatalf("history: %v %v", p, err)
		}
		return p
	}
	f := selection{view: "dashboard", network: "net/a", process: "process/1"}
	verify := func() {
		p := page(f, 0)[0]
		if p.CPU == nil || *p.CPU != 10 || p.Commit == nil || *p.Commit != 25 || len(p.Rates) != 2 || p.Rates["net/a"]["rx_bytes"] != 7 || len(p.Processes) == 0 || !json.Valid(p.Filesystems) || p.Peaks["system"]["cpu_percent"].Max != 95 {
			t.Fatalf("dashboard: %+v", p)
		}
		avg := p.NetworkAverages["net/a"]
		if len(p.NetworkAverages) != 1 || len(avg) != 2 || avg[0].RX == nil || *avg[0].RX != 0 || avg[1].TX != nil {
			t.Fatal(p.NetworkAverages)
		}
		avg = page(f, 30000)[0].NetworkAverages["net/a"]
		if len(avg) != 1 || avg[0].WindowMS != 30000 {
			t.Fatal(avg)
		}
		p = page(selection{view: "system"}, 30000)[0]
		if len(p.NetworkAverages) > 0 || len(p.Rates) > 0 || p.CPU == nil || *p.CPU != 5 || p.Peaks != nil || p.Filesystems != nil {
			t.Fatalf("system: %+v", p)
		}
	}
	verify()
	for _, table := range []string{"metrics_system", "metrics_resource"} {
		if _, err := s.exec(ctx, "DELETE FROM "+table+" WHERE host_id='project'"); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	for _, want := range []int{3, 0} {
		if n, err := s.migrateHistory(ctx); err != nil || n != want {
			t.Fatalf("migration %d, %v", n, err)
		}
	}
	verify()
	for i := 0; i < 2; i++ {
		if err := s.aggregate(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM metric_rollups WHERE host_id='project' AND metric='cpu_percent' AND n=3 AND minimum=10 AND maximum=30 AND p95=30 AND mean=20").Scan(&n); err != nil || n != 3 {
		t.Fatalf("rollups %d, %v", n, err)
	}
	if err := s.prune(ctx, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"metrics_system", "metrics_resource", "samples", "metric_rollups"} {
		if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table + " WHERE host_id='project'").Scan(&n); err != nil || (n != 0) != (table == "metric_rollups") {
			t.Fatalf("%s count %d, %v", table, n, err)
		}
	}
	if err := s.retire(ctx, "project", time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestPackedPayload(t *testing.T) {
	original := map[string]string{"key": strings.Repeat("extension", 512)}
	b, _ := json.Marshal(original)
	z := packPayload(b)
	var got map[string]string
	if len(z) >= len(b) || readPayload(z, &got) != nil || got["key"] != original["key"] {
		t.Fatal("compression round trip")
	}
	if readPayload(z[:len(z)-4], &got) == nil {
		t.Fatal("truncated payload accepted")
	}
}

// Run only against the disposable TimescaleDB CI service.
func TestTimescaleStorage(t *testing.T) {
	dsn := os.Getenv("MONITOR_TIMESCALE_TEST_DSN")
	if dsn == "" {
		t.Skip("no disposable TimescaleDB service")
	}
	s, err := openDatabase("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	p := storagePolicy{timescale: true, compression: 48 * time.Hour, retention: [3]time.Duration{24 * time.Hour, 48 * time.Hour, 72 * time.Hour}}
	for i := 0; i < 2; i++ {
		if err := s.configureStorage(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM timescaledb_information.jobs WHERE hypertable_name IN ('metrics_system','metrics_resource') AND proc_name='policy_compression'").Scan(&n); err != nil || n != 2 {
		t.Fatalf("expected two compression jobs, got %d %v", n, err)
	}
	checkProjection(t, s)
}
