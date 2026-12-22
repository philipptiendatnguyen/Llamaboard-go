//go:build !windows

package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

func setProcGroup(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func killTree(p *os.Process) error { return syscall.Kill(-p.Pid, syscall.SIGKILL) }

// rss reads /proc on Linux and Android; elsewhere it reports the Go runtime's footprint.
func rss() uint64 {
	if b, err := os.ReadFile("/proc/self/statm"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 1 {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			return n * uint64(os.Getpagesize())
		}
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Sys - m.HeapReleased
}

func hideWindow(*exec.Cmd) {}

func webviewDir(string) string { return "" } // the system decides

func viewArgs(Hardware) []string { return nil }

func paintFrame(unsafe.Pointer, bool, [3]uint8, [3]uint8) {} // the title bar follows the system

func attachConsole() {}

func webviewMissing() string { return "" }

func fatalDialog(string) {}
