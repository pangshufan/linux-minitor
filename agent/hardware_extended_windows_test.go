package main

import (
	"testing"
	"time"
	"unsafe"
)

func TestWindowsExtendedMemoryABIAndNative(t *testing.T) {
	var perf performanceInfo
	var page enumPageFileInfo
	var desc dxgiDesc
	var pci nvmlPCI
	if unsafe.Sizeof(perf) != 104 || unsafe.Offsetof(perf.CommitTotal) != 8 || unsafe.Sizeof(page) != 32 || unsafe.Sizeof(desc) != 312 || unsafe.Offsetof(desc.LUID) != 296 || unsafe.Sizeof(pci) != 68 {
		t.Fatalf("Windows x64 ABI mismatch: performance=%d pagefile=%d DXGI=%d PCI=%d", unsafe.Sizeof(perf), unsafe.Sizeof(page), unsafe.Sizeof(desc), unsafe.Sizeof(pci))
	}
	snapshot, _ := readMetrics(1)
	if snapshot.MemoryBytes["commit_limit"] == 0 || snapshot.MemoryBytes["commit_used"] == 0 || snapshot.MemoryBytes["commit_used"] > snapshot.MemoryBytes["commit_limit"] {
		t.Fatalf("system commit missing: %+v issues=%v", snapshot.MemoryBytes, snapshot.Issues)
	}
	if _, ok := snapshot.MemoryBytes["swap_total"]; ok {
		t.Fatal("Windows commit must not be labeled Linux swap")
	}
	if snapshot.MemoryBytes["pagefile_used"] > snapshot.MemoryBytes["pagefile_total"] {
		t.Fatal("invalid pagefile counters")
	}
	// Missing permission must be reported instead of silently returning zero.
	if _, ok := snapshot.MemoryBytes["pagefile_total"]; !ok && snapshot.Issues["memory/pagefile"] == "" {
		t.Fatal("pagefile unavailable without explanation")
	}
}

func TestWindowsPagingNative(t *testing.T) {
	sampler := newPlatformTelemetrySampler(config{})
	defer sampler.close()
	collect := func(id uint64) rawSample {
		snapshot, raw := readMetrics(id)
		sampler.collect(&raw, snapshot)
		return raw
	}
	base := collect(1)
	time.Sleep(1100 * time.Millisecond)
	current := collect(2)
	elapsed := current.at.Sub(base.at)
	w := calculateWindow(current, []rawSample{base}, elapsed, elapsed)
	for _, name := range []string{"pages_input", "pages_output", "page_reads", "page_writes"} {
		value, ok := w.Rates["vm"][name]
		if !ok || value < 0 {
			t.Fatalf("paging counter %s unavailable: %+v issues=%v", name, w.Rates, w.RateIssues)
		}
	}
}

func TestWindowsGPUInventoryNative(t *testing.T) {
	adapters, err := windowsGPUInventory()
	if err != nil {
		t.Skipf("DXGI is unavailable in this environment: %v", err)
	}
	for _, adapter := range adapters {
		if adapter["key"] == "" || adapter["source"] != "DXGI" {
			t.Fatalf("invalid adapter: %+v", adapter)
		}
	}
}

func TestOptionalNVMLMissingLibraryIsNonFatal(t *testing.T) {
	sampler := newNVMLSampler("relative-nvml.dll")
	defer sampler.close()
	if sampler.ready {
		t.Fatal("relative DLL path must not be loaded")
	}
	snapshot := &metricSnapshot{Issues: map[string]string{}}
	sampler.collect(snapshot)
	if snapshot.Issues["gpu/nvml"] == "" {
		t.Fatal("unavailable optional provider must explain why")
	}
}
