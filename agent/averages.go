package main

import (
	"strings"
	"time"

	"monitor/protocol"
)

func automaticWindows(sample time.Duration) string {
	var result []string
	for _, d := range []time.Duration{5 * time.Second, 30 * time.Second} {
		if d > sample && d%sample == 0 && d/sample <= 3600 {
			result = append(result, d.String())
		}
	}
	return strings.Join(result, ",")
}

// Reuse the rolling window whose start is the preceding segment's end.
// Publish only closed intervals. Partial intervals survive the reporting tick.
type networkSegments struct {
	boundaries map[float64]time.Time
	pending    map[string][]protocol.NetworkAverage
	count      int
	truncated  bool
}

func (n *networkSegments) observe(s *metricSnapshot) {
	if len(s.Windows) < 2 {
		return
	}
	if n.boundaries == nil {
		n.boundaries = make(map[float64]time.Time)
	}
	for _, w := range s.Windows[1:] {
		boundary, ok := n.boundaries[w.RequestedMS]
		if !ok || s.Windows[0].Status != "ok" {
			n.boundaries[w.RequestedMS] = s.CollectedAt
			continue
		}
		if w.Start == nil || w.Start.Before(boundary) {
			continue
		}
		n.boundaries[w.RequestedMS] = w.End
		if w.Status != "ok" || w.SamplingGaps != 0 || !w.Start.Equal(boundary) {
			continue
		}
		for key, r := range w.Rates {
			if !strings.HasPrefix(key, "net/") {
				continue
			}
			elapsed := w.RateElapsedMS[key]
			if elapsed <= 0 {
				continue
			}
			point := protocol.NetworkAverage{WindowMS: w.RequestedMS, EndMS: w.End.UnixMilli(), ElapsedMS: elapsed}
			if v, ok := r["rx_bytes"]; ok {
				point.RX = &v
			}
			if v, ok := r["tx_bytes"]; ok {
				point.TX = &v
			}
			if point.RX == nil && point.TX == nil {
				continue
			}
			if n.count >= 32768 {
				n.truncated = true
				continue
			}
			if n.pending == nil {
				n.pending = make(map[string][]protocol.NetworkAverage)
			}
			n.pending[key] = append(n.pending[key], point)
			n.count++
		}
	}
}

func (n *networkSegments) drain(s *metricSnapshot) {
	s.NetworkAverages = n.pending
	s.AveragesTruncated = n.truncated
	n.pending = nil
	n.count = 0
	n.truncated = false
}
