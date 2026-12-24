package main

import (
	"fmt"
	"golang.org/x/sys/windows"
	"path/filepath"
	"strings"
	"unsafe"
)

type nvmlSampler struct {
	dll   *windows.DLL
	procs map[string]*windows.Proc
	issue string
	ready bool
}
type nvmlMemory struct{ Total, Free, Used uint64 }
type nvmlUtil struct{ GPU, Memory uint32 }
type nvmlPCI struct {
	Legacy                                     [16]byte
	Domain, Bus, Device, DeviceID, SubsystemID uint32
	BusID                                      [32]byte
}

func newNVMLSampler(path string) *nvmlSampler {
	s := &nvmlSampler{procs: map[string]*windows.Proc{}}
	paths := []string{path}
	if path == "" {
		system, err := windows.GetSystemDirectory()
		if err == nil {
			paths = []string{filepath.Join(system, "nvml.dll")}
		}
		if program, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0); err == nil {
			paths = append(paths, filepath.Join(program, "NVIDIA Corporation", "NVSMI", "nvml.dll"))
		}
	}
	for _, candidate := range paths {
		if !filepath.IsAbs(candidate) {
			s.issue = "NVML DLL path must be absolute"
			continue
		}
		handle, err := windows.LoadLibraryEx(candidate, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
		if err == nil {
			s.dll = &windows.DLL{Name: candidate, Handle: handle}
			break
		}
		s.issue = err.Error()
	}
	if s.dll == nil {
		if s.issue == "" {
			s.issue = "NVIDIA NVML driver library not found"
		}
		return s
	}
	for _, name := range []string{"nvmlInit_v2", "nvmlShutdown", "nvmlDeviceGetCount_v2", "nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetUUID"} {
		proc, err := s.dll.FindProc(name)
		if err != nil {
			s.issue = err.Error()
			return s
		}
		s.procs[name] = proc
	}
	status, _, _ := s.procs["nvmlInit_v2"].Call()
	if status != 0 {
		s.issue = fmt.Sprintf("nvmlInit_v2 status %d", status)
		return s
	}
	s.ready = true
	s.issue = ""
	return s
}
func (s *nvmlSampler) close() {
	if s.ready {
		s.procs["nvmlShutdown"].Call()
		s.ready = false
	}
	if s.dll != nil {
		s.dll.Release()
		s.dll = nil
	}
}
func (s *nvmlSampler) call(name string, args ...uintptr) uint32 {
	proc := s.procs[name]
	if proc == nil {
		var err error
		proc, err = s.dll.FindProc(name)
		if err != nil {
			return 3
		}
		s.procs[name] = proc
	}
	status, _, _ := proc.Call(args...)
	return uint32(status)
}
func (s *nvmlSampler) collect(snapshot *metricSnapshot) {
	if !s.ready {
		snapshot.Issues["gpu/nvml"] = s.issue
		return
	}
	var count uint32
	if status := s.call("nvmlDeviceGetCount_v2", uintptr(unsafe.Pointer(&count))); status != 0 || count > 256 {
		snapshot.Issues["gpu/nvml"] = fmt.Sprintf("nvmlDeviceGetCount status %d / count %d", status, count)
		return
	}
	for i := uint32(0); i < count; i++ {
		var device uintptr
		if status := s.call("nvmlDeviceGetHandleByIndex_v2", uintptr(i), uintptr(unsafe.Pointer(&device))); status != 0 {
			snapshot.Issues[fmt.Sprintf("gpu/nvml/%d", i)] = fmt.Sprintf("handle status %d", status)
			continue
		}
		uuid := make([]byte, 128)
		if status := s.call("nvmlDeviceGetUUID", device, uintptr(unsafe.Pointer(&uuid[0])), uintptr(len(uuid))); status != 0 {
			snapshot.Issues[fmt.Sprintf("gpu/nvml/%d", i)] = fmt.Sprintf("UUID status %d", status)
			continue
		}
		group := "gpu/nvidia/" + strings.TrimRight(string(uuid), "\x00")
		info := map[string]string{"source": "nvidia_nvml", "window": "driver_defined", "uuid": strings.TrimPrefix(group, "gpu/nvidia/")}
		snapshot.GPUInfo[group] = info
		values := map[string]uint64{}
		snapshot.Gauges[group] = values
		report := func(field string, status uint32) bool {
			if status != 0 {
				snapshot.Issues[group+"/"+field] = fmt.Sprintf("NVML status %d (unsupported or unavailable)", status)
				return false
			}
			return true
		}
		name := make([]byte, 256)
		if report("name", s.call("nvmlDeviceGetName", device, uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)))) {
			info["name"] = strings.TrimRight(string(name), "\x00")
		}
		var memory nvmlMemory
		if report("memory", s.call("nvmlDeviceGetMemoryInfo", device, uintptr(unsafe.Pointer(&memory)))) && memory.Used <= memory.Total {
			values["dedicated_total_bytes"] = memory.Total
			values["dedicated_used_bytes"] = memory.Used
			values["dedicated_free_bytes"] = memory.Free
		}
		var utilization nvmlUtil
		if report("utilization", s.call("nvmlDeviceGetUtilizationRates", device, uintptr(unsafe.Pointer(&utilization)))) {
			values["gpu_percent"] = uint64(utilization.GPU)
			values["memory_controller_percent"] = uint64(utilization.Memory)
		}
		for _, field := range []struct {
			key, proc string
			args      []uintptr
		}{
			{"temperature_celsius", "nvmlDeviceGetTemperature", []uintptr{0}}, {"fan_percent", "nvmlDeviceGetFanSpeed", nil}, {"power_milliwatts", "nvmlDeviceGetPowerUsage", nil},
			{"graphics_clock_mhz", "nvmlDeviceGetClockInfo", []uintptr{0}}, {"memory_clock_mhz", "nvmlDeviceGetClockInfo", []uintptr{2}},
			{"pcie_tx_kb_per_second", "nvmlDeviceGetPcieThroughput", []uintptr{0}}, {"pcie_rx_kb_per_second", "nvmlDeviceGetPcieThroughput", []uintptr{1}},
			{"pcie_link_generation", "nvmlDeviceGetCurrPcieLinkGeneration", nil}, {"pcie_link_width", "nvmlDeviceGetCurrPcieLinkWidth", nil},
		} {
			var value uint32
			args := append([]uintptr{device}, field.args...)
			args = append(args, uintptr(unsafe.Pointer(&value)))
			if report(field.key, s.call(field.proc, args...)) {
				values[field.key] = uint64(value)
			}
		}
		for _, kind := range []struct {
			key   string
			value uintptr
		}{{"ecc_corrected_total", 0}, {"ecc_uncorrected_total", 1}} {
			var value uint64
			if report(kind.key, s.call("nvmlDeviceGetTotalEccErrors", device, kind.value, 1, uintptr(unsafe.Pointer(&value)))) {
				values[kind.key] = value
			}
		}
		var pci nvmlPCI
		if report("pci", s.call("nvmlDeviceGetPciInfo_v3", device, uintptr(unsafe.Pointer(&pci)))) {
			info["pci_bus_id"] = strings.TrimRight(string(pci.BusID[:]), "\x00")
		}
	}
}
