//go:build !windows

package main

type platformDiskSampler struct{}

func newPlatformDiskSampler() *platformDiskSampler               { return &platformDiskSampler{} }
func (*platformDiskSampler) collect(*rawSample, *metricSnapshot) {}
func (*platformDiskSampler) close()                              {}
