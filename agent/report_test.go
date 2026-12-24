package main

import (
	"testing"
	"time"
)

func TestDiagnosticStatesAndPeaks(t *testing.T) {
	a := new(agent)
	c := config{push: 30 * time.Second, sample: time.Second}
	at := time.Now()
	for i, n := range []float64{99, 81, 3} {
		w := metricWindow{Status: "ok", CPU: map[string]map[string]float64{"cpu": {"busy": n}}, Rates: map[string]map[string]float64{"net/x": {"rx_bytes": n}}}
		if i == 0 {
			w.Status = "insufficient_samples"
		}
		s := &metricSnapshot{CollectedAt: at.Add(time.Duration(i) * time.Second), Windows: []metricWindow{w}, MemoryBytes: map[string]uint64{"pagefile_total": 0}, Issues: map[string]string{"memory/commit": "Access is denied."}}
		caps := capabilities(c, s, nil, true)
		if caps["commit"].State != "permission_denied" || caps["pagefile"].State != "not_configured" || i == 0 && caps["paging"].State != "warming_up" {
			t.Fatal(caps)
		}
		a.publish(s, c)
	}
	if a.metrics.Load().Peaks != nil {
		t.Fatal("manual query exposed pending peaks")
	}
	snap := a.reportSample()
	if p := snap.Peaks["system"]["cpu_percent"]; p.Max != 81 || p.Count != 2 || !p.At.Equal(at.Add(time.Second)) {
		t.Fatal(p)
	}
	if snap.Peaks["net/x"]["rx_bytes"].Max != 81 || a.reportSample().Peaks != nil {
		t.Fatal("report boundary")
	}
}
