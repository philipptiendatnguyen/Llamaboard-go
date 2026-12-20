//go:build !windows && !linux

package main

import (
	"os/exec"
	"strconv"
	"strings"
)

// shortcut: no parent-death signal here, so a force-killed app can leave llama-server running.
func startTied(cmd *exec.Cmd) (func(), error) {
	setProcGroup(cmd)
	return func() {}, cmd.Start()
}

func hardware() (hw Hardware) {
	read := func(key string) uint64 {
		out, _ := exec.Command("sysctl", "-n", key).Output()
		n, _ := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
		return n
	}
	return Hardware{RAM: read("hw.memsize"), Cores: int(read("hw.physicalcpu"))}
}
