package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func cpuTimes() (busy, total uint64, ok bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return
	}
	line, _, _ := strings.Cut(string(b), "\n")
	f := strings.Fields(line)
	if len(f) < 6 || f[0] != "cpu" {
		return
	}
	idle := uint64(0)
	for i, v := range f[1:min(len(f), 9)] { // guest time after that is counted in user time already
		n, _ := strconv.ParseUint(v, 10, 64)
		total += n
		if i == 3 || i == 4 { // idle and waiting for disk
			idle += n
		}
	}
	return total - idle, total, true
}

func memory() (total, used uint64) {
	b, _ := os.ReadFile("/proc/meminfo")
	v := map[string]uint64{}
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 1 {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			v[f[0]] = n << 10
		}
	}
	return v["MemTotal:"], v["MemTotal:"] - v["MemAvailable:"]
}

// gpus reads what the amdgpu driver publishes. Other drivers have no such files.
func gpus() []GPU { return drmGPUs("/sys/class/drm") }

func drmGPUs(dir string) (out []GPU) {
	cards, _ := filepath.Glob(filepath.Join(dir, "card*", "device", "gpu_busy_percent"))
	for _, p := range cards {
		dev := filepath.Dir(p)
		num := func(path string, unit float64) *float64 {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
			if err != nil {
				return nil
			}
			return ptr(v * unit)
		}
		g := GPU{Name: "AMD GPU", Util: num(p, 1), Used: num(filepath.Join(dev, "mem_info_vram_used"), 1), Total: num(filepath.Join(dev, "mem_info_vram_total"), 1)}
		if t, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*", "temp1_input")); len(t) > 0 {
			g.Temp = num(t[0], .001)
		}
		out = append(out, g)
	}
	return
}
