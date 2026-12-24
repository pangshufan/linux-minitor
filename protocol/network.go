package protocol

// NetworkAverage is a closed, non-overlapping interval in Snapshot.MetricsJson.
// Rates are bytes per second. Missing directions are distinct from idle ones.
type NetworkAverage struct {
	WindowMS  float64  `json:"window_ms"`
	EndMS     int64    `json:"end_ms"`
	ElapsedMS float64  `json:"elapsed_ms"`
	RX        *float64 `json:"rx_bytes,omitempty"`
	TX        *float64 `json:"tx_bytes,omitempty"`
}
