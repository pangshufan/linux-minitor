package main

import (
	"math"
	"testing"
	"time"
)

func TestWindowWarmupAndGapRecovery(t *testing.T) {
	start := time.Unix(100, 0)
	sample := func(second int) rawSample {
		return rawSample{at: start.Add(time.Duration(second) * time.Second), counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": uint64(second) * 100}}, cpu: map[string][]uint64{"cpu": {uint64(second) * 10, 0, 0, uint64(second) * 90, 0, 0, 0, 0}}}
	}
	first := calculateWindow(sample(0), nil, time.Second, time.Second)
	if first.Status != "insufficient_samples" || len(first.CPU) != 0 || len(first.Rates) != 0 {
		t.Fatalf("first sample must only establish a baseline: %+v", first)
	}
	gap := calculateWindow(sample(10), []rawSample{sample(0)}, time.Second, time.Second)
	if gap.Status != "sampling_gap" || gap.ElapsedMS != 10000 || len(gap.CPU) != 0 || len(gap.Rates) != 0 {
		t.Fatalf("a ten-second average cannot be labeled a one-second measurement: %+v", gap)
	}
	recovered := calculateWindow(sample(11), []rawSample{sample(0), sample(10)}, time.Second, time.Second)
	if recovered.Status != "ok" || recovered.Rates["net/eth0"]["rx_bytes"] != 100 || recovered.CPU["cpu"]["busy"] != 10 {
		t.Fatalf("next regular sample should recover: %+v", recovered)
	}
}

func TestWindowUsesCounterSourceTimeAndIdentity(t *testing.T) {
	start := time.Unix(100, 0)
	base := rawSample{at: start, counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": 100}}, counterAt: map[string]time.Time{"net/eth0": start}, identities: map[string]string{"net/eth0": "2"}}
	current := rawSample{at: start.Add(time.Second), counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": 700}}, counterAt: map[string]time.Time{"net/eth0": start.Add(1200 * time.Millisecond)}, identities: map[string]string{"net/eth0": "2"}}
	w := calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if w.ElapsedMS != 1000 || w.RateElapsedMS["net/eth0"] != 1200 || w.Rates["net/eth0"]["rx_bytes"] != 500 {
		t.Fatalf("must divide by the network source elapsed time: %+v", w)
	}
	current.identities["net/eth0"] = "3"
	w = calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if len(w.Rates) != 0 || w.RateIssues["net/eth0"]["_source"] != "identity_changed_or_unavailable" {
		t.Fatalf("same-name replacement must establish a new baseline: %+v", w)
	}
	current.identities["net/eth0"] = "2"
	current.counterAt["net/eth0"] = start.Add(2 * time.Second)
	w = calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if len(w.Rates) != 0 || w.RateIssues["net/eth0"]["_source"] != "sampling_gap" {
		t.Fatalf("delayed network read must not masquerade as one-second data: %+v", w)
	}
}

func TestWindowSteadyTrafficAndBurstDilution(t *testing.T) {
	start := time.Unix(100, 0)
	sample := func(second int, bytes uint64) rawSample {
		return rawSample{at: start.Add(time.Duration(second) * time.Second), counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": bytes}}}
	}
	base := sample(0, 0)
	for _, seconds := range []int{1, 5} {
		interval := time.Duration(seconds) * time.Second
		w := calculateWindow(sample(seconds, uint64(seconds)*100), []rawSample{base}, interval, interval)
		if w.Rates["net/eth0"]["rx_bytes"] != 100 {
			t.Fatalf("steady traffic must be independent of the interval: %+v", w)
		}
	}
	short := calculateWindow(sample(1, 3000), []rawSample{base}, time.Second, time.Second)
	long := calculateWindow(sample(30, 3000), []rawSample{base}, 30*time.Second, time.Second)
	if short.Rates["net/eth0"]["rx_bytes"] != 3000 || long.Rates["net/eth0"]["rx_bytes"] != 100 || long.SamplingGaps != 1 {
		t.Fatalf("long averages dilute bursts and must report missing short samples: short=%+v long=%+v", short, long)
	}
}

func TestCPUWindowTopologyAndIOWaitDecrease(t *testing.T) {
	start := time.Unix(100, 0)
	base := rawSample{at: start, cpu: map[string][]uint64{"cpu": {10, 0, 0, 90, 10, 0, 0, 0}}}
	current := rawSample{at: start.Add(2 * time.Second), cpu: map[string][]uint64{"cpu": {30, 0, 0, 270, 9, 0, 0, 0}}}
	w := calculateWindow(current, []rawSample{base}, 2*time.Second, time.Second)
	if math.Abs(w.CPU["cpu"]["busy"]-10) > 0.001 {
		t.Fatalf("Linux iowait decrease must not discard valid busy time: %+v", w)
	}
	current.cpu["cpu1"] = []uint64{10, 0, 0, 90, 0, 0, 0, 0}
	w = calculateWindow(current, []rawSample{base}, 2*time.Second, time.Second)
	if len(w.CPU) != 0 || w.CPUIssue == "" {
		t.Fatalf("CPU topology changes must warm up again: %+v", w)
	}
}

func TestWindowUsesActualElapsedTime(t *testing.T) {
	start := time.Unix(100, 0)
	base := rawSample{at: start, counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": 100}}}
	current := rawSample{at: start.Add(1200 * time.Millisecond), counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": 700}}}
	w := calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if w.Status != "ok" || w.ElapsedMS != 1200 || w.Rates["net/eth0"]["rx_bytes"] != 500 {
		t.Fatalf("unexpected window: %+v", w)
	}
}

func TestWindowDropsCounterReset(t *testing.T) {
	start := time.Unix(100, 0)
	sample := func(second int, value uint64) rawSample {
		return rawSample{
			at:       start.Add(time.Duration(second) * time.Second),
			counters: map[string]map[string]uint64{"disk/8:0/sda": {"reads": value}},
		}
	}
	history := []rawSample{sample(0, 100), sample(1, 3)}
	w := calculateWindow(sample(2, 130), history, 2*time.Second, time.Second)
	if w.Status != "ok" || len(w.Rates) != 0 {
		t.Fatalf("rate should be absent after a reset: %+v", w)
	}
	w = calculateWindow(sample(2, 130), history[1:], 2*time.Second, time.Second)
	if w.Status != "insufficient_samples" {
		t.Fatalf("window should still be warming up: %+v", w)
	}
}

func TestDiskBottleneckRates(t *testing.T) {
	start := time.Unix(100, 0)
	base := rawSample{at: start, counters: map[string]map[string]uint64{"disk/8:0/sda": {
		"reads": 0, "writes": 0, "read_time_ms": 0, "write_time_ms": 0, "io_time_ms": 0, "weighted_io_time_ms": 0,
	}}}
	current := rawSample{at: start.Add(2 * time.Second), counters: map[string]map[string]uint64{"disk/8:0/sda": {
		"reads": 100, "writes": 20, "read_time_ms": 250, "write_time_ms": 100, "io_time_ms": 1800, "weighted_io_time_ms": 5000,
	}}}
	w := calculateWindow(current, []rawSample{base}, 2*time.Second, time.Second)
	rates := w.Rates["disk/8:0/sda"]
	for key, want := range map[string]float64{"util_percent": 90, "avg_queue_depth": 2.5, "read_await_ms": 2.5, "write_await_ms": 5} {
		if rates[key] != want {
			t.Fatalf("%s = %v, want %v", key, rates[key], want)
		}
	}
	idle := base
	idle.at = start.Add(time.Second)
	w = calculateWindow(idle, []rawSample{base}, time.Second, time.Second)
	if _, ok := w.Rates["disk/8:0/sda"]["read_await_ms"]; ok {
		t.Fatal("zero completed reads must not generate a false zero latency")
	}
	if w.Rates["disk/8:0/sda"]["util_percent"] != 0 {
		t.Fatal("idle util should be zero")
	}
}

func TestRollingAndClosedNetworkWindows(t *testing.T) {
	if automaticWindows(time.Second) != "5s,30s" || automaticWindows(2*time.Second) != "30s" || automaticWindows(7*time.Second) != "" {
		t.Fatal("automatic window selection")
	}
	start := time.Unix(500, 0)
	var history []rawSample
	var a agent
	c := config{sample: time.Second, push: 30 * time.Second}
	var received uint64
	for i := 0; i <= 60; i++ {
		if i == 30 {
			received += 30000
		}
		current := rawSample{at: start.Add(time.Duration(i) * time.Second), counters: map[string]map[string]uint64{"net/eth0": {"rx_bytes": received, "tx_bytes": uint64(i * 100)}}}
		snap := &metricSnapshot{CollectedAt: current.at}
		for _, d := range []int{1, 5, 30} {
			snap.Windows = append(snap.Windows, calculateWindow(current, history, time.Duration(d)*time.Second, time.Second))
		}
		a.publish(snap, c)
		history = append(history, current)
		if i == 29 {
			if s := a.reportSample(); len(s.NetworkAverages["net/eth0"]) != 5 || s.Windows[2].Status != "insufficient_samples" {
				t.Fatal("premature long window")
			}
		}
		if i == 30 {
			for j, expected := range []float64{30000, 6000, 1000} {
				if n := snap.Windows[j].Rates["net/eth0"]["rx_bytes"]; n != expected {
					t.Fatalf("window %d: %v", j, n)
				}
			}
			if a.metrics.Load().NetworkAverages != nil {
				t.Fatal("manual query consumed the intervals")
			}
		}
		if i == 59 {
			s := a.reportSample()
			points := s.NetworkAverages["net/eth0"]
			if len(points) != 7 || points[0].WindowMS != 5000 || *points[0].RX != 6000 || points[1].WindowMS != 30000 || *points[1].RX != 1000 {
				t.Fatalf("segments: %+v", points)
			}
			for _, pt := range points {
				if *pt.TX != 100 {
					t.Fatal("wrong TX rate")
				}
			}
			if a.reportSample().NetworkAverages != nil {
				t.Fatal("segments sent twice")
			}
		}
	}
}

func TestNetworkSegmentResetAndGap(t *testing.T) {
	start := time.Unix(500, 0)
	var history []rawSample
	var segments networkSegments
	for i := 0; i <= 16; i++ {
		// A reset in RX must not erase a measured zero TX. A missed sample
		// invalidates the whole next segment and starts a fresh baseline.
		if i == 8 {
			continue
		}
		n := i*100 + 100
		if i >= 3 {
			n = (i - 3) * 200
		}
		raw := rawSample{at: start.Add(time.Duration(i) * time.Second), counters: map[string]map[string]uint64{"net/x": {"rx_bytes": uint64(n), "tx_bytes": 0}}}
		s := metricSnapshot{CollectedAt: raw.at}
		for _, d := range []int{1, 5} {
			s.Windows = append(s.Windows, calculateWindow(raw, history, time.Duration(d)*time.Second, time.Second))
		}
		segments.observe(&s)
		history = append(history, raw)
	}
	got := segments.pending["net/x"]
	if len(got) != 2 || got[0].RX != nil || got[0].TX == nil || *got[0].TX != 0 || got[1].EndMS != start.Add(14*time.Second).UnixMilli() || *got[1].RX != 200 {
		t.Fatalf("unexpected recovery: %#v", got)
	}
}
