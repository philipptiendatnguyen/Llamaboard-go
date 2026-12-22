package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// startTied makes the kernel kill the child if this process dies without cleaning up.
func startTied(cmd *exec.Cmd) (func(), error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	return func() {}, cmd.Start()
}

func hardware() (hw Hardware) {
	hw.RAM, _ = memory()
	b, _ := os.ReadFile("/proc/cpuinfo")
	cores, pkg := map[string]bool{}, ""
	for _, l := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(l, ":")
		switch strings.TrimSpace(k) {
		case "physical id":
			pkg = v
		case "core id":
			cores[pkg+"/"+v] = true
		}
	}
	hw.Cores = len(cores) // 0 on ARM: llama-server then picks the thread count itself
	return
}
