//go:build !windows && !linux && !(darwin && cgo)

package main

// cpuTimes has no source here without cgo; the page then shows the value as unavailable.
func cpuTimes() (busy, total uint64, ok bool) { return }
