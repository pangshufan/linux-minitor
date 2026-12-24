package main

import (
	"fmt"
	"math"
	"testing"
	"time"
)

func TestWindowsDiskWindows(t *testing.T) {
	start := time.Unix(100, 0)
	group := "disk/windows/physical/0 C:"
	query := &diskQueryState{calculate: func(key string, a, b diskCounter) (float64, error) {
		switch key {
		case "physical/read_bytes":
			return float64(a.first-b.first) / (float64(a.timestamp-b.timestamp) / 1e7), nil
		case "physical/read_await_ms":
			return float64(a.first-b.first) / 1000 / float64(a.second-b.second), nil
		case "physical/util_percent":
			return 20, nil
		default:
			return 0, fmt.Errorf("unsupported test counter")
		}
	}}
	sample := func(second int, bytes, latencyMS, reads int64) rawSample {
		ticks := uint64(100+second) * 10000000
		return rawSample{at: start.Add(time.Duration(second) * time.Second), diskNative: &diskSample{query: query, values: map[string]map[string]diskCounter{group: {
			"read_bytes": {first: bytes, timestamp: ticks}, "read_await_ms": {first: latencyMS, second: reads, timestamp: ticks}, "util_percent": {first: int64(second) * 10, timestamp: ticks},
		}}}}
	}
	base, middle, current := sample(0, 0, 0, 0), sample(1, 100, 100, 1), sample(2, 400, 190, 10)
	first := calculateWindow(base, nil, time.Second, time.Second)
	if first.Status != "insufficient_samples" || len(first.Rates) != 0 {
		t.Fatalf("first sample: %+v", first)
	}
	short := calculateWindow(current, []rawSample{base, middle}, time.Second, time.Second)
	long := calculateWindow(current, []rawSample{base, middle}, 2*time.Second, time.Second)
	if short.Rates[group]["read_bytes"] != 300 || long.Rates[group]["read_bytes"] != 200 {
		t.Fatalf("raw endpoint rate: short=%+v long=%+v", short, long)
	}
	// 100 ms for one read plus 90 ms for nine reads gives 19 ms, not (100+10)/2.
	if math.Abs(long.Rates[group]["read_await_ms"]-19) > 0.0001 || long.Rates[group]["util_percent"] != 80 || long.RateElapsedMS[group] != 2000 {
		t.Fatalf("disk window conversions: %+v", long)
	}
	idle := sample(3, 400, 190, 10)
	idleWindow := calculateWindow(idle, []rawSample{current}, time.Second, time.Second)
	if _, ok := idleWindow.Rates[group]["read_await_ms"]; ok {
		t.Fatal("no completed operations must omit latency")
	}
	if idleWindow.Rates[group]["read_bytes"] != 0 {
		t.Fatal("idle throughput must remain a valid zero")
	}
	reset := sample(1, 10, 1, 1)
	resetWindow := calculateWindow(current, []rawSample{sample(0, 100, 0, 0), reset}, 2*time.Second, time.Second)
	if _, ok := resetWindow.Rates[group]["read_bytes"]; ok {
		t.Fatal("intermediate counter reset must invalidate longer window")
	}
	missing := middle
	missing.diskNative = nil
	broken := calculateWindow(current, []rawSample{base, missing}, 2*time.Second, time.Second)
	if len(broken.Rates) != 0 {
		t.Fatalf("collection failure must not be bridged: %+v", broken)
	}
	changed := middle
	changed.diskNative = &diskSample{query: &diskQueryState{}, values: middle.diskNative.values}
	if _, _, err := diskWindowValue(current, []rawSample{base, changed}, base, group, "read_bytes", time.Second); err == nil {
		t.Fatal("query changes must invalidate window")
	}
	delayed := sample(1, 100, 100, 1)
	c := delayed.diskNative.values[group]["read_bytes"]
	c.timestamp += 10000000
	delayed.diskNative.values[group]["read_bytes"] = c
	if _, _, err := diskWindowValue(delayed, []rawSample{base}, base, group, "read_bytes", time.Second); err == nil {
		t.Fatal("source time gap must be rejected")
	}
}
