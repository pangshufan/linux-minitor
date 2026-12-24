package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

var version = "dev"
var gitCommit = "unknown"
var buildTime = "unknown"

type buildInfo struct {
	Version  string `json:"version"`
	Commit   string `json:"git_commit"`
	Built    string `json:"built_at"`
	Platform string `json:"platform"`
}

func buildIdentity() buildInfo {
	b := buildInfo{version, gitCommit, buildTime, runtime.GOOS + "/" + runtime.GOARCH}
	if info, ok := debug.ReadBuildInfo(); ok && b.Commit == "unknown" {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				b.Commit = s.Value
			}
		}
	}
	return b
}

var identity = buildIdentity()

type capability struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func classifyIssue(reason string) capability {
	state := "failed"
	v := strings.ToLower(reason)
	for _, s := range []string{"access is denied", "access denied", "permission denied", "0x80070005", "拒绝访问", "权限不足"} {
		if strings.Contains(v, s) {
			state = "permission_denied"
			break
		}
	}
	if strings.Contains(v, "not supported") || strings.Contains(v, "unsupported") {
		state = "unsupported_os"
	}
	return capability{state, reason}
}
func capabilities(c config, s *metricSnapshot, inv *inventorySnapshot, win bool) map[string]capability {
	out := map[string]capability{}
	w := s.Windows[0]
	check := func(name string, available, rate bool, prefixes ...string) {
		if available {
			out[name] = capability{"ok", ""}
			return
		}
		for _, prefix := range prefixes {
			for k, reason := range s.Issues {
				if strings.HasPrefix(k, prefix) {
					out[name] = classifyIssue(reason)
					return
				}
			}
		}
		switch {
		case rate && w.Status == "insufficient_samples":
			out[name] = capability{"warming_up", w.Status}
		case rate && w.Status != "ok":
			out[name] = capability{"failed", w.Status}
		default:
			out[name] = capability{"unavailable", ""}
		}
	}
	has := func(prefix string) bool {
		for k := range w.Rates {
			if strings.HasPrefix(k, prefix) {
				return true
			}
		}
		return false
	}
	_, cpu := w.CPU["cpu"]["busy"]
	check("cpu", cpu, true, "cpu", "/proc/stat")
	if !cpu && w.CPUIssue != "" {
		out["cpu"] = classifyIssue(w.CPUIssue)
	}
	check("memory", s.MemoryBytes["total"] > 0, false, "memory", "/proc/meminfo")
	check("disk", has("disk/"), true, "disk", "/proc/diskstats")
	check("network", has("net/"), true, "network", "/proc/net/dev")
	if !c.processes || (len(c.services) == 0 && c.processNames == "" && c.processMatch == "") {
		out["process"] = capability{"not_configured", ""}
	} else {
		check("process", s.Processes != nil && len(s.Processes.Services) > 0, false, "process")
		if s.Processes != nil {
			for _, svc := range s.Processes.Services {
				for _, issue := range svc.Issues {
					out["process"] = classifyIssue(issue)
					break
				}
			}
		}
	}
	if inv != nil {
		out["hardware"] = capability{"ok", ""}
		for k, v := range inv.Issues {
			if strings.HasPrefix(k, "hardware/") {
				out["hardware"] = classifyIssue(v)
				out[k] = classifyIssue(v)
			}
		}
	} else {
		out["hardware"] = capability{"warming_up", ""}
	}
	if win {
		if !c.windowsGPUNVML {
			out["nvml"] = capability{"not_configured", ""}
		} else {
			native := false
			for k := range s.GPUInfo {
				if strings.HasPrefix(k, "gpu/nvidia/") {
					native = true
				}
			}
			check("nvml", native, false, "gpu/nvml", "nvml")
		}
		_, commit := s.MemoryBytes["commit_limit"]
		total, pf := s.MemoryBytes["pagefile_total"]
		check("commit", commit, false, "memory/commit")
		check("pagefile", pf, false, "memory/pagefile", "memory/commit")
		if pf && total == 0 {
			out["pagefile"] = capability{"not_configured", ""}
		}
		_, in := w.Rates["vm"]["pages_input"]
		_, o := w.Rates["vm"]["pages_output"]
		check("paging", in && o, true, "memory/pages_", "telemetry/pages_", "telemetry/pdh")
		check("gpu", has("gpu/"), true, "telemetry/gpu", "telemetry/pdh", "gpu/")
	} else {
		check("swap", s.MemoryBytes["swap_total"] > 0, false, "/proc/meminfo")
		if n, ok := s.MemoryBytes["swap_total"]; ok && n == 0 {
			out["swap"] = capability{"not_configured", ""}
		}
		for _, k := range []string{"commit", "pagefile", "paging", "gpu"} {
			out[k] = capability{"unsupported_os", ""}
		}
	}
	return out
}

// Diagnostics never open a connection or include credentials and process command lines.
func diagnose(c config, platform string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*c.sample+45*time.Second)
	defer cancel()
	a := &agent{hostID: c.hostID}
	a.collectInventory(ctx, platform)
	a.collectFilesystems()
	done := make(chan struct{})
	go func() { defer close(done); a.collectMetrics(ctx, c) }()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	defer func() { cancel(); <-done }()
	for {
		select {
		case <-ctx.Done():
			return errors.New("diagnostic sampling timed out")
		case <-tick.C:
			s := a.metrics.Load()
			if s == nil || s.SampleID < 3 {
				continue
			}
			report := map[string]any{"agent": identity, "capabilities": s.Capabilities, "memory_bytes": s.MemoryBytes, "page_files": s.PageFiles, "issues": s.Issues, "base_window": s.Windows[0]}
			if inv := a.inventory.Load(); inv != nil {
				report["inventory_issues"] = inv.Issues
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(report)
		}
	}
}

type peak struct {
	Max   float64   `json:"max"`
	At    time.Time `json:"at"`
	Count int       `json:"count"`
}
type peakSet map[string]map[string]peak

func (p peakSet) add(group, name string, value float64, t time.Time) {
	if p[group] == nil {
		p[group] = map[string]peak{}
	}
	v := p[group][name]
	if v.Count == 0 || value > v.Max {
		v.Max = value
		v.At = t
	}
	v.Count++
	p[group][name] = v
}
func (a *agent) publish(s *metricSnapshot, c config) {
	s.Agent = identity
	s.Capabilities = capabilities(c, s, a.inventory.Load(), runtime.GOOS == "windows")
	if fs := a.filesystems.Load(); fs == nil {
		s.Capabilities["filesystem"] = capability{"warming_up", ""}
	} else if fs.Issue != "" {
		s.Capabilities["filesystem"] = classifyIssue(fs.Issue)
	} else {
		s.Capabilities["filesystem"] = capability{"ok", ""}
	}
	a.reportMu.Lock()
	defer a.reportMu.Unlock()
	// Bound retention even during long outages. A new connection discards stale peaks.
	if a.peaks == nil || s.CollectedAt.Sub(a.peakStart) > c.push+c.sample {
		a.peaks = peakSet{}
		a.peakStart = s.CollectedAt
	}
	w := s.Windows[0]
	if w.Status == "ok" {
		if n, ok := w.CPU["cpu"]["busy"]; ok {
			a.peaks.add("system", "cpu_percent", n, s.CollectedAt)
		}
		for k, r := range w.Rates {
			if _, ok := a.peaks[k]; !ok && len(a.peaks) >= 2048 {
				continue
			}
			for field, n := range r {
				switch field {
				case "cpu_percent", "rx_bytes", "tx_bytes", "read_bytes", "write_bytes", "util_percent", "read_await_ms", "write_await_ms", "busy_percent", "pages_input", "pages_output":
					a.peaks.add(k, field, n, s.CollectedAt)
				}
			}
		}
	}
	if total := s.MemoryBytes["total"]; total > 0 {
		if used, ok := s.MemoryBytes["used"]; ok {
			a.peaks.add("system", "memory_percent", 100*float64(used)/float64(total), s.CollectedAt)
		}
	}
	a.segments.observe(s)
	a.metrics.Store(s)
}
func (a *agent) reportSample() *metricSnapshot {
	a.reportMu.Lock()
	defer a.reportMu.Unlock()
	s := a.metrics.Load()
	if s == nil {
		return nil
	}
	copy := *s
	copy.Peaks = a.peaks
	a.segments.drain(&copy)
	a.peaks = nil
	return &copy
}
