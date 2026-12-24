package main

import (
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"monitor/internal/transport"
	"monitor/protocol"
)

//go:embed web/*
var webAssets embed.FS

func (h *hub) webRoutes(user, password string) http.Handler {
	mux := http.NewServeMux()
	files, _ := fs.Sub(webAssets, "web")
	mux.Handle("GET /", http.FileServer(http.FS(files)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/hosts", h.listHosts)
	mux.HandleFunc("GET /api/hosts/{id}", h.hostDetails)
	mux.HandleFunc("DELETE /api/hosts/{id}", h.retireHost)
	mux.HandleFunc("GET /api/hosts/{id}/history", h.hostHistory)
	mux.HandleFunc("GET /api/hosts/{id}/rollups", h.rollups)
	mux.HandleFunc("POST /api/hosts/{id}/query/{kind}", h.liveQuery)
	h.alertRoutes(mux)
	h.agentCertificateRoutes(mux)
	return h.authenticatedWeb(user, password, mux)
}

type hostSummary struct {
	Agent        json.RawMessage `json:"agent,omitempty"`
	CPUSelection json.RawMessage `json:"cpu_selection,omitempty"`
	Addresses    []string        `json:"ip_addresses"`
	ID           string          `json:"host_id"`
	Name         string          `json:"hostname"`
	OS           string          `json:"os"`
	Arch         string          `json:"architecture"`
	BootedAt     string          `json:"booted_at"`
	LastSeenMS   int64           `json:"last_seen_ms"`
	Online       bool            `json:"online"`
	Collection   string          `json:"collection_status"`
	CPU          *float64        `json:"cpu_percent"`
	Memory       *float64        `json:"memory_percent"`
	Root         *float64        `json:"root_percent"`
}

func (h *hub) listHosts(w http.ResponseWriter, r *http.Request) {
	records, err := h.store.hosts(r.Context(), "")
	if err != nil {
		storageError(w, err)
		return
	}
	summaries := make([]hostSummary, 0, len(records))
	now := time.Now()
	for _, record := range records {
		h.state(&record, now)
		summaries = append(summaries, summarize(record))
	}
	writeJSON(w, http.StatusOK, summaries)
}

func summarize(record hostRecord) hostSummary {
	result := hostSummary{ID: record.ID, Name: record.ID, LastSeenMS: record.LastSeenMS,
		Online: record.Online, Collection: record.Collecting}
	var inventory struct {
		System   map[string]string `json:"system"`
		Hardware struct {
			Interfaces []struct {
				Addresses []string `json:"addresses"`
			} `json:"network_interfaces"`
		} `json:"hardware"`
	}
	var metric struct {
		Agent    json.RawMessage   `json:"agent"`
		BootedAt string            `json:"booted_at"`
		Memory   map[string]uint64 `json:"memory_bytes"`
		Windows  []struct {
			CPUSelection json.RawMessage               `json:"cpu_selection"`
			CPU          map[string]map[string]float64 `json:"cpu_percent"`
		} `json:"windows"`
	}
	var filesystems struct {
		Mounts []struct {
			Target   string            `json:"target"`
			Capacity map[string]uint64 `json:"capacity"`
		} `json:"mounts"`
	}
	_ = json.Unmarshal(record.Inventory, &inventory)
	_ = json.Unmarshal(record.Metrics, &metric)
	result.Agent = metric.Agent
	_ = json.Unmarshal(record.Filesystems, &filesystems)
	if name := inventory.System["hostname"]; name != "" {
		result.Name = name
	}
	unique := make(map[netip.Addr]bool)
	for _, nic := range inventory.Hardware.Interfaces {
		for _, raw := range nic.Addresses {
			var address netip.Addr
			if prefix, err := netip.ParsePrefix(raw); err == nil {
				address = prefix.Addr()
			} else if parsed, err := netip.ParseAddr(raw); err == nil {
				address = parsed
			}
			address = address.Unmap()
			if address.IsValid() && !address.IsLoopback() && !address.IsUnspecified() &&
				!address.IsMulticast() && !address.IsLinkLocalUnicast() {
				unique[address] = true
			}
		}
	}
	ips := make([]netip.Addr, 0, len(unique))
	for ip := range unique {
		ips = append(ips, ip)
	}
	sort.Slice(ips, func(i, j int) bool { return ips[i].Compare(ips[j]) < 0 })
	result.Addresses = make([]string, 0, len(ips))
	for _, ip := range ips {
		result.Addresses = append(result.Addresses, ip.String())
	}
	result.OS = inventory.System["pretty_name"]
	result.Arch = inventory.System["architecture"]
	result.BootedAt = metric.BootedAt
	if result.BootedAt == "" {
		result.BootedAt = inventory.System["booted_at"]
	}
	if len(metric.Windows) > 0 {
		result.CPUSelection = metric.Windows[0].CPUSelection
		if busy, ok := metric.Windows[0].CPU["cpu"]["busy"]; ok {
			result.CPU = &busy
		}
	}
	result.Memory = utilization(metric.Memory, "used", "total")
	for _, mount := range filesystems.Mounts {
		if mount.Target == "/" || strings.EqualFold(mount.Target, inventory.System["system_volume"]) {
			result.Root = utilization(mount.Capacity, "used_bytes", "total_bytes")
			break
		}
	}
	return result
}

func (h *hub) hostDetails(w http.ResponseWriter, r *http.Request) {
	records, err := h.store.hosts(r.Context(), r.PathValue("id"))
	if err != nil {
		storageError(w, err)
		return
	}
	if len(records) == 0 {
		writeError(w, http.StatusNotFound, "unknown host")
		return
	}
	h.state(&records[0], time.Now())
	writeJSON(w, http.StatusOK, records[0])
}

func (h *hub) hostHistory(w http.ResponseWriter, r *http.Request) {
	duration := time.Hour
	if value := r.URL.Query().Get("range"); value != "" {
		var err error
		duration, err = time.ParseDuration(value)
		if err != nil || duration <= 0 || duration > 7*24*time.Hour {
			writeError(w, http.StatusBadRequest, "range must be between 0 and 168h")
			return
		}
	}
	since := time.Now().Add(-duration)
	if value := r.URL.Query().Get("since_ms"); value != "" {
		ms, err := strconv.ParseInt(value, 10, 64)
		if err != nil || ms < 0 {
			writeError(w, http.StatusBadRequest, "since_ms must be a nonnegative Unix timestamp in milliseconds")
			return
		}
		if cursor := time.UnixMilli(ms); cursor.After(since) {
			since = cursor
		}
	}
	var window float64
	if raw := r.URL.Query().Get("window_ms"); raw != "" {
		var err error
		window, err = strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(window) || math.IsInf(window, 0) || window < 0 {
			writeError(w, http.StatusBadRequest, "window_ms must be a finite nonnegative duration")
			return
		}
	}
	processKey := r.URL.Query().Get("process_key")
	if len(processKey) > 256 {
		writeError(w, http.StatusBadRequest, "process_key is too long")
		return
	}
	// Pin the newest sample while reading backwards. Offset also handles
	// multiple samples with the same millisecond timestamp.
	until := int64(1<<63 - 1)
	limit, offset := 3000, 0
	var err error
	q := r.URL.Query()
	if q.Has("until_ms") {
		until, err = strconv.ParseInt(q.Get("until_ms"), 10, 64)
	}
	if err == nil && q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err == nil && q.Has("offset") {
		offset, err = strconv.Atoi(q.Get("offset"))
	}
	if err != nil || until < 0 || limit < 1 || limit > 3000 || offset < 0 || offset >= 3000 {
		writeError(w, 400, "invalid history bounds")
		return
	}
	f, ok := dashboardSelection(r)
	if !ok {
		writeError(w, 400, "invalid dashboard selection")
		return
	}
	var points []historyPoint
	if f.view == "" {
		points, err = h.store.historyPage(r.Context(), r.PathValue("id"), since, window, until, min(limit, 3000-offset), offset, processKey)
	} else {
		points, err = h.store.dashboardPage(r.Context(), r.PathValue("id"), since, window, until, min(limit, 3000-offset), offset, f)
	}
	if err != nil {
		storageError(w, err)
		return
	}
	w.Header().Add("Vary", "Accept-Encoding")
	if len(points) > 1 && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		if err := json.NewEncoder(z).Encode(points); err != nil {
			log.Printf("history response: %v", err)
		}
		if err := z.Close(); err != nil {
			log.Printf("history gzip: %v", err)
		}
		return
	}
	writeJSON(w, http.StatusOK, points)
}

func acceptsGzip(header string) bool {
	for _, token := range strings.Split(header, ",") {
		name, params, hasParams := strings.Cut(token, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if !hasParams {
			return true
		}
		k, v, _ := strings.Cut(params, "=")
		quality, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return strings.EqualFold(strings.TrimSpace(k), "q") && err == nil && quality > 0 && quality <= 1
	}
	return false
}

func (h *hub) liveQuery(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "application/json required")
		return
	}
	id := r.PathValue("id")
	if !transport.ValidHostID(id) {
		writeError(w, http.StatusBadRequest, "invalid host ID")
		return
	}
	kind := protocol.Query_KIND_LATEST
	switch r.PathValue("kind") {
	case "inventory":
		kind = protocol.Query_KIND_INVENTORY
	case "latest":
	default:
		writeError(w, http.StatusBadRequest, "unsupported query")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	snap, err := h.query(ctx, id, kind)
	switch {
	case errors.Is(err, errOffline):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errBusy):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "agent query timed out")
	case err != nil:
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeJSON(w, http.StatusOK, struct {
			Metrics     json.RawMessage `json:"metrics,omitempty"`
			Filesystems json.RawMessage `json:"filesystems,omitempty"`
			Inventory   json.RawMessage `json:"inventory,omitempty"`
		}{snap.MetricsJson, snap.FilesystemsJson, snap.InventoryJson})
	}
}

func storageError(w http.ResponseWriter, err error) {
	log.Printf("read storage: %v", err)
	writeError(w, http.StatusInternalServerError, "storage unavailable")
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}
