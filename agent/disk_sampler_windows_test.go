package main

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestPDHDiskArrayABI(t *testing.T) {
	var item pdhRawItem
	if unsafe.Sizeof(item) != 48 || unsafe.Offsetof(item.value) != 8 {
		t.Fatal("PDH_RAW_COUNTER_ITEM_W does not match Windows x64 ABI")
	}
}

func TestPDHDiskNative(t *testing.T) {
	sampler := newPlatformDiskSampler()
	defer sampler.close()
	if sampler.query == 0 || len(sampler.handles) == 0 {
		t.Fatalf("native PDH disk counters unavailable: %v", sampler.issues)
	}
	collect := func() rawSample {
		raw := rawSample{at: time.Now()}
		snapshot := &metricSnapshot{Issues: map[string]string{}}
		sampler.collect(&raw, snapshot)
		if len(raw.diskNative.values) == 0 {
			t.Fatalf("no disk instances: %v", snapshot.Issues)
		}
		return raw
	}
	base := collect()
	file, err := os.CreateTemp(t.TempDir(), "disk-workload")
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 1024*1024)
	for i := 0; i < 8; i++ {
		if _, err = file.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err = file.Sync(); err != nil {
		t.Fatal(err)
	}
	file.Close()
	time.Sleep(1100 * time.Millisecond)
	current := collect()
	elapsed := current.at.Sub(base.at)
	w := calculateWindow(current, []rawSample{base}, elapsed, elapsed)
	physical, logical := false, false
	for group, rates := range w.Rates {
		if strings.HasSuffix(group, "/_Total") {
			t.Fatal("aggregate instance must be excluded")
		}
		if _, ok := rates["read_bytes"]; !ok {
			continue
		}
		physical = physical || strings.HasPrefix(group, "disk/windows/physical/")
		logical = logical || strings.HasPrefix(group, "disk/windows/logical/")
		for _, field := range []string{"read_bytes", "write_bytes", "reads", "writes", "avg_queue_depth", "util_percent"} {
			value, ok := rates[field]
			if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				t.Fatalf("invalid %s on %s: %+v issues=%v", field, group, rates, w.RateIssues)
			}
		}
		if rates["util_percent"] > 100 {
			t.Fatalf("busy percentage out of range: %v", rates)
		}
	}
	if !physical || !logical {
		t.Fatalf("missing physical/logical disk rates: %+v issues=%v", w.Rates, w.RateIssues)
	}
}
