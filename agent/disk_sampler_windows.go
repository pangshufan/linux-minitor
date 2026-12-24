package main

import (
	"fmt"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var pdhGetRawArray = pdh.NewProc("PdhGetRawCounterArrayW")

type pdhRawItem struct {
	name  *uint16
	value pdhRawCounter
}
type platformDiskSampler struct {
	query   uintptr
	handles map[string]uintptr
	state   *diskQueryState
	issues  map[string]string
}

func newPlatformDiskSampler() *platformDiskSampler {
	paths := map[string]string{}
	for _, kind := range []struct{ name, object string }{{"physical", "PhysicalDisk"}, {"logical", "LogicalDisk"}} {
		for _, field := range windowsDiskFields {
			paths[kind.name+"/"+field.name] = `\` + kind.object + `(*)\` + field.counter
		}
	}
	return newWindowsPDHSampler(paths, "disk")
}
func newWindowsPDHSampler(paths map[string]string, prefix string) *platformDiskSampler {
	s := &platformDiskSampler{handles: map[string]uintptr{}, issues: map[string]string{}}
	s.state = &diskQueryState{calculate: s.calculate}
	for _, proc := range []*windows.LazyProc{pdhOpenQuery, pdhAddCounter, pdhCollect, pdhGetRaw, pdhGetRawArray, pdhCalculate, pdhCloseQuery} {
		if err := proc.Find(); err != nil {
			s.issues[prefix+"/pdh"] = err.Error()
			return s
		}
	}
	status, _, _ := pdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&s.query)))
	if uint32(status) != 0 {
		s.issues[prefix+"/pdh"] = fmt.Sprintf("PdhOpenQuery status 0x%08x", uint32(status))
		return s
	}
	for key, path := range paths {
		u, _ := windows.UTF16PtrFromString(path)
		var handle uintptr
		status, _, _ := pdhAddCounter.Call(s.query, uintptr(unsafe.Pointer(u)), 0, uintptr(unsafe.Pointer(&handle)))
		if uint32(status) != 0 {
			s.issues[prefix+"/"+key] = fmt.Sprintf("PdhAddEnglishCounter status 0x%08x", uint32(status))
			continue
		}
		s.handles[key] = handle
	}
	return s
}
func (s *platformDiskSampler) close() {
	if s.query != 0 {
		pdhCloseQuery.Call(s.query)
		s.query = 0
	}
}
func (s *platformDiskSampler) collect(raw *rawSample, snapshot *metricSnapshot) {
	native := &diskSample{query: s.state, values: map[string]map[string]diskCounter{}}
	raw.diskNative = native
	for key, issue := range s.issues {
		snapshot.Issues[key] = issue
	}
	if s.query == 0 {
		return
	}
	status, _, _ := pdhCollect.Call(s.query)
	if uint32(status) != 0 {
		snapshot.Issues["disk/pdh"] = fmt.Sprintf("PdhCollectQueryData status 0x%08x", uint32(status))
		return
	}
	for key, handle := range s.handles {
		values, err := readPDHDiskArray(handle)
		if err != nil {
			snapshot.Issues["disk/"+key] = err.Error()
			continue
		}
		kind, field, _ := strings.Cut(key, "/")
		for name, value := range values {
			if name == "_Total" {
				continue
			}
			group := "disk/windows/" + kind + "/" + name
			if native.values[group] == nil {
				native.values[group] = map[string]diskCounter{}
			}
			native.values[group][field] = value
		}
	}
}
func readPDHDiskArray(handle uintptr) (map[string]diskCounter, error) {
	const moreData = 0x800007d2
	// Repeat the size query if instances appear between the two calls.
	for attempt := 0; attempt < 3; attempt++ {
		var size, count uint32
		status, _, _ := pdhGetRawArray.Call(handle, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
		if uint32(status) != moreData && uint32(status) != 0 {
			return nil, fmt.Errorf("PdhGetRawCounterArray sizing status 0x%08x", uint32(status))
		}
		if size == 0 {
			return nil, fmt.Errorf("no performance counter instances")
		}
		if size > 16*1024*1024 {
			return nil, fmt.Errorf("performance counter buffer exceeds 16 MiB")
		}
		buffer := make([]byte, int(size))
		status, _, _ = pdhGetRawArray.Call(handle, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), uintptr(unsafe.Pointer(&buffer[0])))
		if uint32(status) == moreData {
			continue
		}
		if uint32(status) != 0 {
			return nil, fmt.Errorf("PdhGetRawCounterArray status 0x%08x", uint32(status))
		}
		if uint64(count)*uint64(unsafe.Sizeof(pdhRawItem{})) > uint64(len(buffer)) {
			return nil, fmt.Errorf("invalid performance counter array length")
		}
		result := map[string]diskCounter{}
		for _, item := range unsafe.Slice((*pdhRawItem)(unsafe.Pointer(&buffer[0])), int(count)) {
			if item.name == nil || item.value.Status > 1 {
				continue
			}
			name := windows.UTF16PtrToString(item.name)
			if name == "" {
				continue
			}
			result[name] = diskCounter{first: item.value.First, second: item.value.Second, timestamp: filetimeTicks(item.value.Timestamp), multi: item.value.MultiCount}
		}
		runtime.KeepAlive(buffer)
		if len(result) == 0 {
			return nil, fmt.Errorf("no valid performance counter instances")
		}
		return result, nil
	}
	return nil, fmt.Errorf("performance instances changed during array read")
}
func (s *platformDiskSampler) calculate(key string, newer, older diskCounter) (float64, error) {
	handle := s.handles[key]
	if handle == 0 {
		return 0, fmt.Errorf("disk counter handle unavailable")
	}
	raw := func(v diskCounter) pdhRawCounter {
		return pdhRawCounter{Timestamp: windows.Filetime{LowDateTime: uint32(v.timestamp), HighDateTime: uint32(v.timestamp >> 32)}, First: v.first, Second: v.second, MultiCount: v.multi}
	}
	a, b := raw(newer), raw(older)
	var formatted pdhFormatted
	// DOUBLE | NOSCALE | NOCAP100: keep bytes/s and seconds in their native
	// units instead of applying a provider's display-oriented default scale.
	status, _, _ := pdhCalculate.Call(handle, 0x200|0x1000|0x8000, uintptr(unsafe.Pointer(&a)), uintptr(unsafe.Pointer(&b)), uintptr(unsafe.Pointer(&formatted)))
	if uint32(status) != 0 || formatted.Status > 1 {
		return 0, fmt.Errorf("PdhCalculateCounterFromRawValue status 0x%08x / counter 0x%08x", uint32(status), formatted.Status)
	}
	return formatted.Value, nil
}
