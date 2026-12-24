package main

import (
	"fmt"
	"time"
	"unsafe"
)

type platformTelemetrySampler struct {
	pdh  *platformDiskSampler
	nvml *nvmlSampler
}

func newPlatformTelemetrySampler(c config) *platformTelemetrySampler {
	paths := map[string]string{
		"pages_input": `\Memory\Pages Input/sec`, "pages_output": `\Memory\Pages Output/sec`, "page_reads": `\Memory\Page Reads/sec`, "page_writes": `\Memory\Page Writes/sec`,
		"gpu_engine": `\GPU Engine(*)\Utilization Percentage`, "gpu_dedicated": `\GPU Adapter Memory(*)\Dedicated Usage`, "gpu_shared": `\GPU Adapter Memory(*)\Shared Usage`,
		"gpu_process_dedicated": `\GPU Process Memory(*)\Dedicated Usage`, "gpu_process_shared": `\GPU Process Memory(*)\Shared Usage`,
	}
	s := &platformTelemetrySampler{pdh: newWindowsPDHSampler(paths, "telemetry")}
	if c.windowsGPUNVML {
		s.nvml = newNVMLSampler(c.windowsNVMLPath)
	}
	return s
}
func (s *platformTelemetrySampler) close() {
	s.pdh.close()
	if s.nvml != nil {
		s.nvml.close()
	}
}
func (s *platformTelemetrySampler) collect(raw *rawSample, snapshot *metricSnapshot) {
	if snapshot.Gauges == nil {
		snapshot.Gauges = map[string]map[string]uint64{}
	}
	snapshot.GPUInfo = map[string]map[string]string{}
	if s.nvml != nil {
		s.nvml.collect(snapshot)
	}
	native := &gpuRawSample{query: s.pdh.state, engines: map[string]diskCounter{}, processes: map[int]string{}}
	raw.gpuNative = native
	if snapshot.Processes != nil {
		for _, p := range snapshot.Processes.Items {
			native.processes[int(p.PID)] = p.Key
		}
	}
	for key, issue := range s.pdh.issues {
		snapshot.Issues[key] = issue
	}
	if s.pdh.query == 0 {
		return
	}
	status, _, _ := pdhCollect.Call(s.pdh.query)
	if uint32(status) != 0 {
		snapshot.Issues["telemetry/pdh"] = fmt.Sprintf("PdhCollectQueryData status 0x%08x", uint32(status))
		return
	}
	for _, field := range []string{"pages_input", "pages_output", "page_reads", "page_writes"} {
		handle := s.pdh.handles[field]
		if handle == 0 {
			continue
		}
		var value pdhRawCounter
		status, _, _ := pdhGetRaw.Call(handle, 0, uintptr(unsafe.Pointer(&value)))
		if uint32(status) != 0 || value.Status > 1 || value.First < 0 {
			snapshot.Issues["memory/"+field] = fmt.Sprintf("PDH status 0x%08x / counter 0x%08x", uint32(status), value.Status)
			continue
		}
		setValue(raw.counters, "vm", field, uint64(value.First))
	}
	markCounterSource(raw, "vm", time.Now())
	for _, field := range []string{"gpu_engine", "gpu_dedicated", "gpu_shared", "gpu_process_dedicated", "gpu_process_shared"} {
		handle := s.pdh.handles[field]
		if handle == 0 {
			continue
		}
		values, err := readPDHDiskArray(handle)
		if err != nil {
			snapshot.Issues["telemetry/"+field] = err.Error()
			continue
		}
		for name, value := range values {
			info, ok := parseGPUInstance(name)
			if !ok {
				continue
			}
			if field == "gpu_engine" {
				native.engines[name] = value
				snapshot.GPUInfo[info.group] = map[string]string{"source": "windows_pdh", "adapter_key": info.adapter, "window": "configured"}
				continue
			}
			if value.first < 0 {
				continue
			}
			key := "dedicated_used_bytes"
			if field == "gpu_shared" || field == "gpu_process_shared" {
				key = "shared_used_bytes"
			}
			group := info.group
			if field == "gpu_process_dedicated" || field == "gpu_process_shared" {
				group = native.processes[info.pid]
				if group == "" {
					continue
				}
				key = "gpu_" + key
			} else {
				snapshot.GPUInfo[group] = map[string]string{"source": "windows_pdh", "adapter_key": info.adapter, "window": "configured"}
			}
			previous := snapshot.Gauges[group][key]
			if uint64(value.first) <= ^uint64(0)-previous {
				setValue(snapshot.Gauges, group, key, previous+uint64(value.first))
			} else {
				snapshot.Issues["telemetry/"+field] = "GPU memory counter overflow"
			}
		}
	}
}
