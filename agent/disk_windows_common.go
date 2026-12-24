package main

import (
	"fmt"
	"math"
	"time"
)

// Portable raw PDH records keep window validation testable on non-Windows hosts.
type diskCounter struct {
	first, second int64
	timestamp     uint64 // Windows FILETIME ticks (100 ns)
	multi         uint32
}
type diskQueryState struct {
	calculate func(string, diskCounter, diskCounter) (float64, error)
}
type diskSample struct {
	query  *diskQueryState
	values map[string]map[string]diskCounter
}
type diskField struct{ name, counter string }

var windowsDiskFields = []diskField{
	{"read_bytes", "Disk Read Bytes/sec"}, {"write_bytes", "Disk Write Bytes/sec"},
	{"reads", "Disk Reads/sec"}, {"writes", "Disk Writes/sec"},
	{"read_await_ms", "Avg. Disk sec/Read"}, {"write_await_ms", "Avg. Disk sec/Write"},
	{"avg_queue_depth", "Avg. Disk Queue Length"}, {"util_percent", "% Idle Time"},
}

func diskCounterKey(group, field string) string {
	// The group begins disk/windows/{physical,logical}/instance.
	for _, kind := range []string{"physical", "logical"} {
		prefix := "disk/windows/" + kind + "/"
		if len(group) >= len(prefix) && group[:len(prefix)] == prefix {
			return kind + "/" + field
		}
	}
	return ""
}

func diskWindowValue(current rawSample, history []rawSample, base rawSample, group, field string, sample time.Duration) (float64, float64, error) {
	native := current.diskNative
	if native == nil || native.query == nil || native.query.calculate == nil {
		return 0, 0, fmt.Errorf("counter unavailable")
	}
	newer, ok := native.values[group][field]
	if !ok {
		return 0, 0, fmt.Errorf("counter unavailable")
	}
	endpoint := newer
	var previous diskCounter
	found := false
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base.at); i-- {
		olderSample := history[i].diskNative
		if olderSample == nil || olderSample.query != native.query {
			return 0, 0, fmt.Errorf("counter missing or query changed inside window")
		}
		older, ok := olderSample.values[group][field]
		if !ok || older.timestamp >= newer.timestamp || older.first > newer.first || older.second > newer.second || older.multi != newer.multi {
			return 0, 0, fmt.Errorf("counter missing, reset, or timestamp did not advance")
		}
		previous = older
		newer = older
		found = true
	}
	if !found {
		return 0, 0, fmt.Errorf("baseline unavailable")
	}
	elapsed := time.Duration(endpoint.timestamp-previous.timestamp) * 100 * time.Nanosecond
	if current.at.Sub(base.at) <= sample+sample/2 && !regularSampleInterval(elapsed, sample) {
		return 0, millis(elapsed), fmt.Errorf("sampling_gap")
	}
	// PERF_AVERAGE_TIMER's second value is the operation count, not elapsed time.
	if (field == "read_await_ms" || field == "write_await_ms") && endpoint.second == previous.second {
		return 0, millis(elapsed), fmt.Errorf("no_completed_operations")
	}
	value, err := native.query.calculate(diskCounterKey(group, field), endpoint, previous)
	if err != nil {
		return 0, millis(elapsed), err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return 0, millis(elapsed), fmt.Errorf("invalid counter value")
	}
	switch field {
	case "read_await_ms", "write_await_ms":
		value *= 1000
	case "util_percent":
		value = max(0, min(100, 100-value))
	}
	return value, millis(elapsed), nil
}

func calculateDiskWindows(w *metricWindow, current rawSample, history []rawSample, base rawSample, sample time.Duration) {
	if current.diskNative == nil {
		return
	}
	for group := range current.diskNative.values {
		rates := map[string]float64{}
		for _, field := range windowsDiskFields {
			value, elapsed, err := diskWindowValue(current, history, base, group, field.name, sample)
			if err != nil {
				setRateIssue(w, group, field.name, err.Error())
				continue
			}
			rates[field.name] = value
			if elapsed > 0 {
				w.RateElapsedMS[group] = elapsed
			}
		}
		if len(rates) > 0 {
			w.Rates[group] = rates
		}
	}
}
