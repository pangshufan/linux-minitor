//go:build !windows

package main

type platformTelemetrySampler struct{}

func newPlatformTelemetrySampler(config) *platformTelemetrySampler {
	return &platformTelemetrySampler{}
}
func (*platformTelemetrySampler) collect(*rawSample, *metricSnapshot) {}
func (*platformTelemetrySampler) close()                              {}
