package main

import (
	"log"
	"os"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var kernel32 = windows.NewLazySystemDLL("kernel32.dll")

// startTied puts the child in a job that Windows kills when this process ends, however it ends.
func startTied(cmd *exec.Cmd) (func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, h)
		windows.CloseHandle(h)
	}
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		windows.CloseHandle(job)
		return nil, err
	}
	return func() { windows.CloseHandle(job) }, nil
}

// hardware reports installed RAM and physical cores.
func hardware() (hw Hardware) {
	var mem struct {
		Length, Load                                                uint32
		Total, Avail, PageTotal, PageAvail, VirtTotal, VirtAvail, x uint64
	}
	mem.Length = uint32(unsafe.Sizeof(mem))
	if r, _, _ := kernel32.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&mem))); r != 0 {
		hw.RAM = mem.Total
	}
	proc := kernel32.NewProc("GetLogicalProcessorInformationEx")
	var size uint32
	proc.Call(0 /* RelationProcessorCore */, 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		return
	}
	buf := make([]byte, size)
	if r, _, _ := proc.Call(0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size))); r == 0 {
		return
	}
	for off := uint32(0); off+8 <= size; {
		n := *(*uint32)(unsafe.Pointer(&buf[off+4]))
		if n == 0 {
			break
		}
		hw.Cores++
		off += n
	}
	return
}

// attachConsole lets --headless print to the terminal that started this windowed program.
func attachConsole() {
	// Read before attaching: redirected output has a handle already and must keep it.
	out, _ := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE)
	errh, _ := windows.GetStdHandle(windows.STD_ERROR_HANDLE)
	if r, _, _ := kernel32.NewProc("AttachConsole").Call(^uintptr(0)); r == 0 {
		return
	}
	con, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	if out == 0 || out == windows.InvalidHandle {
		os.Stdout = con
	}
	if errh == 0 || errh == windows.InvalidHandle {
		os.Stderr = con
		log.SetOutput(con)
	}
}

func webviewMissing() string {
	const key = `Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`
	for _, k := range []struct {
		root registry.Key
		path string
	}{{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\` + key}, {registry.LOCAL_MACHINE, `SOFTWARE\` + key}, {registry.CURRENT_USER, `Software\` + key}} {
		if h, err := registry.OpenKey(k.root, k.path, registry.QUERY_VALUE); err == nil {
			v, _, err := h.GetStringValue("pv")
			h.Close()
			if err == nil && v != "" && v != "0.0.0.0" {
				return ""
			}
		}
	}
	return "Llamaboard-go needs the Microsoft Edge WebView2 Runtime.\n\nInstall it from\nhttps://developer.microsoft.com/microsoft-edge/webview2/\nand start the app again."
}

func fatalDialog(msg string) {
	text, _ := windows.UTF16PtrFromString(msg)
	title, _ := windows.UTF16PtrFromString("Llamaboard-go")
	windows.MessageBox(0, text, title, windows.MB_OK|windows.MB_ICONERROR)
}
