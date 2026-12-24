package main

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func TestSMBIOSInventoryAndMalformedRecords(t *testing.T) {
	record := func(kind byte, length int, texts ...string) []byte {
		b := make([]byte, length)
		b[0] = kind
		b[1] = byte(length)
		for _, s := range texts {
			b = append(b, []byte(s)...)
			b = append(b, 0)
		}
		b = append(b, 0)
		if len(texts) == 0 {
			b = append(b, 0)
		}
		return b
	}
	system := record(1, 8, "Example vendor", "Server model", "v1", "serial")
	copy(system[4:8], []byte{1, 2, 3, 4})
	array := record(16, 15)
	array[5] = 3
	binary.LittleEndian.PutUint16(array[13:15], 2)
	dimm := record(17, 40, "DIMM A1", "Bank A", "Memory vendor", "ABC", "Part 123")
	dimm[16] = 1
	dimm[17] = 2
	dimm[23] = 3
	dimm[24] = 4
	dimm[26] = 5
	dimm[18] = 34
	binary.LittleEndian.PutUint16(dimm[12:14], 0x7fff)
	binary.LittleEndian.PutUint32(dimm[28:32], 32768)
	binary.LittleEndian.PutUint16(dimm[32:34], 4800)
	empty := record(17, 40, "DIMM A2")
	empty[16] = 1
	table := append(append(append(system, array...), dimm...), empty...)
	info, err := parseSMBIOS(table)
	if err != nil {
		t.Fatal(err)
	}
	if info["dmi"].(map[string]string)["product_name"] != "Server model" || info["memory_slots_total"] != 2 {
		t.Fatalf("missing platform data: %+v", info)
	}
	devices := info["memory_devices"].([]map[string]any)
	if len(devices) != 2 || devices[0]["size_bytes"] != uint64(32<<30) || devices[0]["type"] != "DDR5" || devices[0]["configured_speed_mts"] != uint32(4800) || devices[1]["populated"] != false {
		t.Fatalf("bad DIMM information: %+v", devices)
	}
	for _, data := range [][]byte{{1, 0, 0, 0}, {1, 20, 0, 0}, {1, 4, 0, 0, 1}, {9, 4, 0, 0, 0, 0}} {
		// A short but otherwise valid record must be ignored, never indexed blindly.
		_, err := parseSMBIOS(data)
		if data[0] != 9 && err == nil {
			t.Fatalf("accepted malformed firmware: %v", data)
		}
	}
	if _, ok := pagesToBytes(math.MaxUint64, 4096); ok {
		t.Fatal("page multiplication overflow accepted")
	}
	if n, ok := pagesToBytes(3, 4096); !ok || n != 12288 {
		t.Fatal("page conversion failed")
	}
}

func TestGPUAggregatesProcessesPerEngineAndUsesBusiestEngine(t *testing.T) {
	names := []string{"pid_10_luid_0x0_0x123_phys_0_eng_0_engtype_3D", "pid_11_luid_0x0_0x123_phys_0_eng_0_engtype_3D", "pid_10_luid_0x0_0x123_phys_0_eng_1_engtype_Copy"}
	start := time.Unix(100, 0)
	query := &diskQueryState{calculate: func(_ string, a, b diskCounter) (float64, error) { return float64(a.first - b.first), nil }}
	makeSample := func(second int, values []int64) rawSample {
		native := &gpuRawSample{query: query, engines: map[string]diskCounter{}, processes: map[int]string{10: "process/10/100", 11: "process/11/200"}}
		for i, name := range names {
			native.engines[name] = diskCounter{first: values[i], second: int64(second) * 100, timestamp: uint64(100+second) * 10000000}
		}
		return rawSample{at: start.Add(time.Duration(second) * time.Second), gpuNative: native}
	}
	base := makeSample(0, []int64{0, 0, 0})
	current := makeSample(1, []int64{30, 40, 50})
	w := calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	group := "gpu/windows/00000000-00000123/phys_0"
	if w.Rates[group]["engine_0_3D"] != 70 || w.Rates[group]["busy_percent"] != 70 || w.Rates["process/10/100"]["gpu_percent"] != 50 {
		t.Fatalf("GPU aggregation must sum the same engine, then take max across engines: %+v", w)
	}
	if _, ok := parseGPUInstance("invalid adapter"); ok {
		t.Fatal("unrecognized identity accepted")
	}
	// Losing a contributing process invalidates that engine and the card's overall value.
	delete(current.gpuNative.engines, names[1])
	w = calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if _, ok := w.Rates[group]["busy_percent"]; ok {
		t.Fatal("partial GPU coverage produced a misleading overall value")
	}
	if w.Rates[group]["engine_1_Copy"] != 50 {
		t.Fatal("independent valid engines must remain available")
	}
	// A reused monitored PID must not inherit the old process's counter history.
	current = makeSample(1, []int64{30, 40, 50})
	current.gpuNative.processes[10] = "process/10/999"
	w = calculateWindow(current, []rawSample{base}, time.Second, time.Second)
	if _, ok := w.Rates["process/10/999"]["gpu_percent"]; ok {
		t.Fatal("PID reuse bridged two process identities")
	}
	// Longer windows require intermediate records to remain available.
	current = makeSample(2, []int64{30, 40, 50})
	w = calculateWindow(current, []rawSample{base, {at: start.Add(time.Second)}}, 2*time.Second, time.Second)
	if len(w.Rates) != 0 {
		t.Fatalf("missing native sample was bridged: %+v", w)
	}
}

func FuzzSMBIOSBounds(f *testing.F) {
	f.Add([]byte{127, 4, 0, 0, 0, 0})
	f.Add([]byte{17, 4, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) { parseSMBIOS(data) })
}
