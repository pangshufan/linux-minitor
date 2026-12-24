package main

import (
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var psapi = windows.NewLazySystemDLL("psapi.dll")
var getPerformanceInfo = psapi.NewProc("GetPerformanceInfo")
var enumPageFiles = psapi.NewProc("EnumPageFilesW")

type performanceInfo struct {
	Size                                                                                                                                    uint32
	CommitTotal, CommitLimit, CommitPeak, PhysicalTotal, PhysicalAvailable, SystemCache, KernelTotal, KernelPaged, KernelNonpaged, PageSize uintptr
	HandleCount, ProcessCount, ThreadCount                                                                                                  uint32
}
type enumPageFileInfo struct {
	Size, Reserved                   uint32
	TotalSize, TotalInUse, PeakUsage uintptr
}

// One stable callback avoids leaking a syscall callback allocation each second.
var pageFileMu sync.Mutex
var pageFileRows []map[string]any
var pageFileTotal, pageFileUsed, pageFilePeak, pageFilePageSize uint64
var pageFileInvalid bool
var pageFileCallback = windows.NewCallback(func(_ uintptr, info *enumPageFileInfo, name *uint16) uintptr {
	total, ok := pagesToBytes(uint64(info.TotalSize), pageFilePageSize)
	used, ok2 := pagesToBytes(uint64(info.TotalInUse), pageFilePageSize)
	peak, ok3 := pagesToBytes(uint64(info.PeakUsage), pageFilePageSize)
	if !ok || !ok2 || !ok3 || used > total || ^uint64(0)-pageFileTotal < total || ^uint64(0)-pageFileUsed < used || ^uint64(0)-pageFilePeak < peak {
		pageFileInvalid = true
		return 0
	}
	pageFileRows = append(pageFileRows, map[string]any{"name": windows.UTF16PtrToString(name), "total_bytes": total, "used_bytes": used, "peak_bytes": peak})
	pageFileTotal += total
	pageFileUsed += used
	pageFilePeak += peak
	return 1
})

func readWindowsExtendedMemory(s *metricSnapshot) {
	var info performanceInfo
	info.Size = uint32(unsafe.Sizeof(info))
	ok, _, err := getPerformanceInfo.Call(uintptr(unsafe.Pointer(&info)), uintptr(info.Size))
	if ok == 0 || info.PageSize == 0 {
		s.Issues["memory/commit"] = fmt.Sprintf("GetPerformanceInfo: %v", err)
		return
	}
	if s.MemoryBytes == nil {
		s.MemoryBytes = map[string]uint64{}
	}
	if info.CommitTotal <= info.CommitLimit {
		for key, n := range map[string]uintptr{"commit_used": info.CommitTotal, "commit_limit": info.CommitLimit, "commit_peak": info.CommitPeak, "commit_available": info.CommitLimit - info.CommitTotal} {
			if bytes, valid := pagesToBytes(uint64(n), uint64(info.PageSize)); valid {
				s.MemoryBytes[key] = bytes
			} else {
				s.Issues["memory/commit"] = "page count overflow"
			}
		}
	} else {
		s.Issues["memory/commit"] = "invalid commit counters"
	}
	pageFileMu.Lock()
	defer pageFileMu.Unlock()
	pageFileRows = nil
	pageFileTotal = 0
	pageFileUsed = 0
	pageFilePeak = 0
	pageFileInvalid = false
	pageFilePageSize = uint64(info.PageSize)
	ok, _, err = enumPageFiles.Call(pageFileCallback, 0)
	runtime.KeepAlive(info)
	if ok == 0 || pageFileInvalid {
		s.Issues["memory/pagefile"] = fmt.Sprintf("EnumPageFilesW failed or returned invalid data: %v", err)
		return
	}
	s.PageFiles = pageFileRows
	s.MemoryBytes["pagefile_total"] = pageFileTotal
	s.MemoryBytes["pagefile_used"] = pageFileUsed
	s.MemoryBytes["pagefile_peak_sum"] = pageFilePeak
}
