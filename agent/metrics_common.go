package main

import (
	"context"
	"strings"
	"time"

	"monitor/protocol"
)

type metricSnapshot struct {
	NetworkAverages   map[string][]protocol.NetworkAverage `json:"network_averages,omitempty"`
	AveragesTruncated bool                                 `json:"network_averages_truncated,omitempty"`
	Agent             buildInfo                            `json:"agent"`
	Capabilities      map[string]capability                `json:"capabilities,omitempty"`
	Peaks             peakSet                              `json:"peaks,omitempty"`
	PageFiles         []map[string]any                     `json:"page_files,omitempty"`
	GPUInfo           map[string]map[string]string         `json:"gpu_info,omitempty"`

	Processes        *processSnapshot             `json:"processes,omitempty"`
	SampleID         uint64                       `json:"sample_id"`
	CollectedAt      time.Time                    `json:"collected_at"`
	SampleIntervalMS float64                      `json:"sample_interval_ms"`
	BootedAt         *time.Time                   `json:"booted_at,omitempty"`
	UptimeSeconds    *float64                     `json:"uptime_seconds,omitempty"`
	LoadAverage      []float64                    `json:"load_average_1m_5m_15m,omitempty"`
	MemoryBytes      map[string]uint64            `json:"memory_bytes,omitempty"`
	MemoryAvailable  string                       `json:"memory_available_source"`
	Gauges           map[string]map[string]uint64 `json:"gauges,omitempty"`
	Windows          []metricWindow               `json:"windows"`
	Issues           map[string]string            `json:"issues,omitempty"`
}

type metricWindow struct {
	CPUIssue      string                        `json:"cpu_issue,omitempty"`
	SamplingGaps  int                           `json:"sampling_gaps,omitempty"`
	RateElapsedMS map[string]float64            `json:"rate_elapsed_ms,omitempty"`
	RateIssues    map[string]map[string]string  `json:"rate_issues,omitempty"`
	CPUSelection  *cpuSelection                 `json:"cpu_selection,omitempty"`
	ServiceStatus map[string]map[string]string  `json:"service_status,omitempty"`
	RequestedMS   float64                       `json:"requested_ms"`
	Start         *time.Time                    `json:"window_start,omitempty"`
	End           time.Time                     `json:"window_end"`
	ElapsedMS     float64                       `json:"elapsed_ms,omitempty"`
	Status        string                        `json:"status"`
	Rates         map[string]map[string]float64 `json:"rates,omitempty"`
	CPU           map[string]map[string]float64 `json:"cpu_percent,omitempty"`
}

type rawSample struct {
	diskNative *diskSample
	gpuNative  *gpuRawSample
	counterAt  map[string]time.Time
	identities map[string]string
	cpuNative  any
	services   map[string]rawService
	at         time.Time
	cpu        map[string][]uint64
	counters   map[string]map[string]uint64
}

func (a *agent) collectMetrics(ctx context.Context, c config) {
	var id uint64
	cpuSampler := newPlatformCPUSampler(c)
	defer cpuSampler.close()
	diskSampler := newPlatformDiskSampler()
	defer diskSampler.close()
	telemetry := newPlatformTelemetrySampler(c)
	defer telemetry.close()
	processes := newProcessCollector()
	defer processes.close()
	longest := c.sample
	for _, window := range c.windows {
		longest = max(longest, window)
	}
	history := make([]rawSample, 0, int(longest/c.sample)+2)
	periodically(ctx, c.sample, true, func() {
		id++
		s, raw := readMetrics(id)
		cpuSampler.collect(&raw)
		diskSampler.collect(&raw, s)
		processes.collect(c, s, &raw)
		telemetry.collect(&raw, s)
		if len(history) > 0 {
			s.SampleIntervalMS = millis(raw.at.Sub(history[len(history)-1].at))
		}
		for _, window := range c.windows {
			s.Windows = append(s.Windows, calculateWindow(raw, history, window, c.sample))
		}
		if len(history) == cap(history) {
			copy(history, history[1:])
			history = history[:len(history)-1]
		}
		history = append(history, raw)
		a.publish(s, c)
	})
}

func millis(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func calculateWindow(current rawSample, history []rawSample, requested, sample time.Duration) metricWindow {
	w := metricWindow{RequestedMS: millis(requested), End: current.at, Status: "insufficient_samples"}
	if len(history) == 0 {
		return w
	}
	base := history[len(history)-1]
	if requested != sample {
		target := current.at.Add(-requested)
		for i := len(history) - 2; i >= 0; i-- {
			if distance(history[i].at.Sub(target)) >= distance(base.at.Sub(target)) {
				break
			}
			base = history[i]
		}
		if distance(base.at.Sub(target)) > sample/2 {
			return w
		}
	}

	elapsed := current.at.Sub(base.at)
	if elapsed <= 0 {
		w.Status = "invalid_interval"
		return w
	}
	w.Start, w.ElapsedMS = &base.at, millis(elapsed)
	// A delayed/catch-up sample cannot be presented as a nominal short window.
	if requested == sample && !regularSampleInterval(elapsed, sample) {
		w.Status = "sampling_gap"
		w.SamplingGaps = 1
		return w
	}
	nextAt := current.at
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base.at); i-- {
		if !regularSampleInterval(nextAt.Sub(history[i].at), sample) {
			w.SamplingGaps++
		}
		nextAt = history[i].at
	}
	w.Status = "ok"
	w.RateElapsedMS = make(map[string]float64)
	w.RateIssues = make(map[string]map[string]string)
	w.Rates = make(map[string]map[string]float64)
	for group, counters := range current.counters {
		if !sameCounterIdentity(current, base, group) {
			setRateIssue(&w, group, "_source", "identity_changed_or_unavailable")
			continue
		}
		groupElapsed := counterTimestamp(current, group).Sub(counterTimestamp(base, group))
		if groupElapsed <= 0 {
			setRateIssue(&w, group, "_source", "invalid_interval")
			continue
		}
		w.RateElapsedMS[group] = millis(groupElapsed)
		if requested == sample && !regularSampleInterval(groupElapsed, sample) {
			setRateIssue(&w, group, "_source", "sampling_gap")
			continue
		}
		rates := make(map[string]float64)
		for name, value := range counters {
			previous, ok := base.counters[group][name]
			if !ok || value < previous {
				setRateIssue(&w, group, name, "insufficient_or_reset")
				continue
			}
			// A missing or reset counter inside a longer window invalidates its rate.
			if requested != sample && !counterContinuous(history, base.at, group, name, value, current) {
				setRateIssue(&w, group, name, "discontinuous_counter")
				continue
			}
			rates[name] = float64(value-previous) / groupElapsed.Seconds()
		}
		if strings.HasPrefix(group, "process/") {
			if cpu, ok := rates["cpu_time_ns"]; ok {
				rates["cpu_percent"] = cpu / 10000000
			}
		}
		if strings.HasPrefix(group, "disk/") {
			if busy, ok := rates["io_time_ms"]; ok {
				rates["util_percent"] = min(100, busy/10)
			}
			if weighted, ok := rates["weighted_io_time_ms"]; ok {
				rates["avg_queue_depth"] = weighted / 1000
			}
			if n, ok := rates["reads"]; ok && n > 0 {
				if ms, ok := rates["read_time_ms"]; ok {
					rates["read_await_ms"] = ms / n
				}
			}
			if n, ok := rates["writes"]; ok && n > 0 {
				if ms, ok := rates["write_time_ms"]; ok {
					rates["write_await_ms"] = ms / n
				}
			}
		}
		if len(rates) > 0 {
			w.Rates[group] = rates
		}
	}
	w.CPU = make(map[string]map[string]float64)
	cpuTopologyOK := cpuTopologyContinuous(current, history, base.at)
	if !cpuTopologyOK {
		w.CPUIssue = "processor_topology_changed_or_missing"
	}
	for name, counters := range current.cpu {
		previous := base.cpu[name]
		if len(previous) != len(counters) {
			continue
		}
		if !cpuTopologyOK {
			continue
		}
		if requested != sample && !cpuContinuous(history, base.at, name, counters) {
			continue
		}
		if usage := cpuPercent(counters, previous); usage != nil {
			w.CPU[name] = usage
		}
	}
	calculatePlatformCPU(&w, current, history, base)
	calculateDiskWindows(&w, current, history, base, sample)
	calculateGPUWindow(&w, current, history, base, sample)
	calculateServiceRates(&w, current, history, base)
	return w
}

func distance(d time.Duration) time.Duration {
	return d.Abs()
}

func counterContinuous(history []rawSample, base time.Time, group, key string, next uint64, current rawSample) bool {
	nextAt := counterTimestamp(current, group)
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base); i-- {
		value, ok := history[i].counters[group][key]
		at := counterTimestamp(history[i], group)
		if !ok || value > next || !sameCounterIdentity(current, history[i], group) || !at.Before(nextAt) {
			return false
		}
		nextAt = at
		next = value
	}
	return true
}

func cpuContinuous(history []rawSample, base time.Time, key string, next []uint64) bool {
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base); i-- {
		values := history[i].cpu[key]
		if len(values) != len(next) {
			return false
		}
		for j, value := range values {
			if value > next[j] && j != 4 { // Linux permits iowait to decrease.
				return false
			}
		}
		next = values
	}
	return true
}

func cpuPercent(current, previous []uint64) map[string]float64 {
	names := []string{"user", "nice", "system", "idle", "iowait", "irq", "softirq", "steal"}
	if len(current) != len(names) || len(previous) != len(names) {
		return nil
	}
	var total uint64
	delta := make([]uint64, len(names))
	for i := range names {
		if current[i] < previous[i] {
			if names[i] == "iowait" {
				continue
			}
			return nil
		}
		delta[i] = current[i] - previous[i]
		total += delta[i]
	}
	if total == 0 {
		return nil
	}
	values := make(map[string]float64, len(names)+1)
	for i, name := range names {
		values[name] = 100 * float64(delta[i]) / float64(total)
	}
	values["busy"] = 100 - values["idle"] - values["iowait"]
	return values
}

func setValue(groups map[string]map[string]uint64, group, key string, value uint64) {
	if groups[group] == nil {
		groups[group] = make(map[string]uint64)
	}
	groups[group][key] = value
}

func regularSampleInterval(elapsed, expected time.Duration) bool {
	return elapsed >= expected/2 && elapsed <= expected+expected/2
}

func counterTimestamp(sample rawSample, group string) time.Time {
	if at, ok := sample.counterAt[group]; ok {
		return at
	}
	return sample.at
}

func markCounterSource(sample *rawSample, prefix string, at time.Time) {
	if sample.counterAt == nil {
		sample.counterAt = make(map[string]time.Time)
	}
	for group := range sample.counters {
		if strings.HasPrefix(group, prefix) {
			sample.counterAt[group] = at
		}
	}
}

func sameCounterIdentity(a, b rawSample, group string) bool {
	current, hasCurrent := a.identities[group]
	previous, hasPrevious := b.identities[group]
	if !hasCurrent && !hasPrevious {
		return true
	}
	return hasCurrent && hasPrevious && current != "" && current == previous
}

func setRateIssue(w *metricWindow, group, field, reason string) {
	if w.RateIssues[group] == nil {
		w.RateIssues[group] = map[string]string{}
	}
	w.RateIssues[group][field] = reason
}

func cpuTopologyContinuous(current rawSample, history []rawSample, base time.Time) bool {
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base); i-- {
		if len(current.cpu) != len(history[i].cpu) {
			return false
		}
		for name := range current.cpu {
			if _, ok := history[i].cpu[name]; !ok {
				return false
			}
		}
	}
	return true
}
