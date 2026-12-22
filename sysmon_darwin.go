package main

import (
	"os/exec"
	"regexp"
	"strconv"

	"golang.org/x/sys/unix"
)

func memory() (total, used uint64) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, 0
	}
	free, err := unix.SysctlUint32("kern.memorystatus_level") // percent the system still considers available
	if err != nil || free > 100 {
		return total, 0
	}
	return total, total / 100 * uint64(100-free)
}

func gpus() []GPU {
	out, _ := exec.Command("ioreg", "-r", "-d", "1", "-c", "IOAccelerator").Output()
	return parseIOReg(string(out))
}

var (
	ioLoad  = regexp.MustCompile(`"Device Utilization %"\s*=\s*(\d+)`)
	ioBytes = regexp.MustCompile(`"In use system memory"\s*=\s*(\d+)`)
	ioModel = regexp.MustCompile(`"model"\s*=\s*<?"([^"]+)"`)
)

// parseIOReg reads the graphics driver's statistics. It covers one card: its memory is shared with the system.
func parseIOReg(text string) []GPU {
	m := ioLoad.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	g := GPU{Name: "GPU"}
	v, _ := strconv.ParseFloat(m[1], 64)
	g.Util = &v
	if m := ioBytes.FindStringSubmatch(text); m != nil {
		b, _ := strconv.ParseFloat(m[1], 64)
		g.Used = &b
	}
	if m := ioModel.FindStringSubmatch(text); m != nil {
		g.Name = m[1]
	}
	return []GPU{g}
}
