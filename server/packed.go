package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"sync"
)

// Only pack extension fields. SQL columns remain queryable, and old servers
// can still read the unmodified samples ledger after a rollback.
var payloadWriters = sync.Pool{New: func() any { w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed); return w }}

func packPayload(b []byte) []byte {
	if len(b) < 1024 {
		return b
	}
	var out bytes.Buffer
	w := payloadWriters.Get().(*gzip.Writer)
	w.Reset(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	w.Reset(io.Discard)
	payloadWriters.Put(w)
	if out.Len() >= len(b) {
		return b
	}
	return out.Bytes()
}
func readPayload(raw []byte, v any) error {
	if !bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		return json.Unmarshal(raw, v)
	}
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 64<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
