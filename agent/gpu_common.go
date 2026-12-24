package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type gpuRawSample struct {
	query     *diskQueryState
	engines   map[string]diskCounter
	processes map[int]string
}
type gpuInstance struct {
	adapter, group, engine string
	pid                    int
}

var gpuLUIDPattern = regexp.MustCompile(`(?i)luid_(0x[0-9a-f]+)_(0x[0-9a-f]+)_phys_([0-9]+)`)
var gpuPIDPattern = regexp.MustCompile(`(?:^|_)pid_([0-9]+)_`)
var gpuEnginePattern = regexp.MustCompile(`_eng_([0-9]+)_engtype_(.+)$`)

func parseGPUInstance(name string) (gpuInstance, bool) {
	match := gpuLUIDPattern.FindStringSubmatch(name)
	if match == nil {
		return gpuInstance{}, false
	}
	high, e1 := strconv.ParseUint(match[1][2:], 16, 32)
	low, e2 := strconv.ParseUint(match[2][2:], 16, 32)
	if e1 != nil || e2 != nil {
		return gpuInstance{}, false
	}
	adapter := fmt.Sprintf("gpu/windows/%08x-%08x", high, low)
	result := gpuInstance{adapter: adapter, group: adapter + "/phys_" + match[3]}
	if pid := gpuPIDPattern.FindStringSubmatch(name); pid != nil {
		result.pid, _ = strconv.Atoi(pid[1])
	}
	if engine := gpuEnginePattern.FindStringSubmatch(name); engine != nil {
		result.engine = "engine_" + engine[1] + "_" + engine[2]
	}
	return result, true
}
func gpuEngineValue(current rawSample, history []rawSample, base rawSample, name string, sample time.Duration) (float64, error) {
	native := current.gpuNative
	if native == nil || native.query == nil || native.query.calculate == nil {
		return 0, fmt.Errorf("GPU counter unavailable")
	}
	newer, ok := native.engines[name]
	if !ok {
		return 0, fmt.Errorf("GPU instance exited")
	}
	endpoint := newer
	found := false
	for i := len(history) - 1; i >= 0 && !history[i].at.Before(base.at); i-- {
		olderSample := history[i].gpuNative
		if olderSample == nil || olderSample.query != native.query {
			return 0, fmt.Errorf("GPU query changed or unavailable")
		}
		older, ok := olderSample.engines[name]
		if !ok || older.first > newer.first || older.second > newer.second || older.timestamp >= newer.timestamp || older.multi != newer.multi {
			return 0, fmt.Errorf("GPU instance missing or reset inside window")
		}
		if info, ok := parseGPUInstance(name); ok && native.processes[info.pid] != "" && native.processes[info.pid] != olderSample.processes[info.pid] {
			return 0, fmt.Errorf("monitored process identity changed")
		}
		newer = older
		found = true
	}
	if !found {
		return 0, fmt.Errorf("GPU baseline unavailable")
	}
	elapsed := time.Duration(endpoint.timestamp-newer.timestamp) * 100 * time.Nanosecond
	if current.at.Sub(base.at) <= sample+sample/2 && !regularSampleInterval(elapsed, sample) {
		return 0, fmt.Errorf("GPU sampling gap")
	}
	value, err := native.query.calculate("gpu_engine", endpoint, newer)
	if err != nil {
		return 0, err
	}
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid GPU counter value")
	}
	return min(100, value), nil
}
func calculateGPUWindow(w *metricWindow, current rawSample, history []rawSample, base rawSample, sample time.Duration) {
	if current.gpuNative == nil {
		return
	}
	names := map[string]bool{}
	for name := range current.gpuNative.engines {
		names[name] = true
	}
	if base.gpuNative != nil {
		for name := range base.gpuNative.engines {
			names[name] = true
		}
	}
	sums := map[string]map[string]float64{}
	invalid := map[string]map[string]bool{}
	add := func(group, engine string, value float64, err error) {
		if sums[group] == nil {
			sums[group] = map[string]float64{}
			invalid[group] = map[string]bool{}
		}
		if err != nil {
			invalid[group][engine] = true
			setRateIssue(w, group, engine, err.Error())
		} else {
			sums[group][engine] += value
		}
	}
	for name := range names {
		info, ok := parseGPUInstance(name)
		if !ok || info.engine == "" {
			continue
		}
		value, err := gpuEngineValue(current, history, base, name, sample)
		add(info.group, info.engine, value, err)
		if key := current.gpuNative.processes[info.pid]; key != "" {
			add(key, "gpu_"+strings.TrimPrefix(info.group, "gpu/")+"_"+info.engine, value, err)
		}
	}
	for group, engines := range sums {
		busy := 0.0
		complete := len(invalid[group]) == 0
		for engine, value := range engines {
			if invalid[group][engine] {
				continue
			}
			if w.Rates[group] == nil {
				w.Rates[group] = map[string]float64{}
			}
			value = min(100, value)
			w.Rates[group][engine] = value
			busy = max(busy, value)
		}
		if complete && len(engines) > 0 {
			if strings.HasPrefix(group, "process/") {
				w.Rates[group]["gpu_percent"] = busy
			} else {
				w.Rates[group]["busy_percent"] = busy
			}
		}
	}
}
