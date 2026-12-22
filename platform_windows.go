package main

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"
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
	hw.RAM, _ = memory()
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

// viewArgs keeps the web view small. The first flag has it collect garbage early instead of letting 40 MB pile up
// while a reply is written. Without DirectComposition the processor puts the picture together: that saves another
// 30 MB and stays smooth up to about Full HD, so only small computers do it.
func viewArgs(hw Hardware) []string {
	args := []string{"--js-flags=--optimize-for-size,--max-semi-space-size=1"}
	size := windows.NewLazySystemDLL("user32.dll").NewProc("GetSystemMetrics")
	w, _, _ := size.Call(0)
	h, _, _ := size.Call(1)
	if hw.tight() && int32(w)*int32(h) <= 1920*1200 {
		args = append(args, "--disable-direct-composition")
	}
	return args
}

// webviewDir is where the window keeps its browser data. By default that is a folder named after the program
// file, so every download with a new version in its name would start with empty settings.
func webviewDir(home string) string {
	dir := filepath.Join(home, "webview")
	if os.Getenv("ETUDE_HOME") != "" {
		return dir
	}
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		dir = filepath.Join(base, "Llamaboard-go", "WebView2")
	}
	const storage = `EBWebView\Default\Local Storage`
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		return dir
	}
	// First start of a version with a fixed folder: bring along what the last one before it had stored.
	olds, _ := filepath.Glob(filepath.Join(os.Getenv("APPDATA"), "llamaboard*.exe", storage))
	newest, at := "", time.Time{}
	for _, o := range olds {
		if st, err := os.Stat(o); err == nil && st.ModTime().After(at) {
			newest, at = o, st.ModTime()
		}
	}
	if newest != "" {
		if err := os.CopyFS(filepath.Join(dir, storage), os.DirFS(newest)); err != nil {
			logger.Warn("settings of the last version not copied", "error", err)
		}
	}
	return dir
}

// paintFrame gives the title bar the colours of the page.
func paintFrame(window unsafe.Pointer, dark bool, back, ink [3]uint8) {
	set := func(attribute uint32, v uint32) {
		windows.DwmSetWindowAttribute(windows.HWND(window), attribute, unsafe.Pointer(&v), 4) // Windows 10 only knows the first one
	}
	rgb := func(c [3]uint8) uint32 { return uint32(c[0]) | uint32(c[1])<<8 | uint32(c[2])<<16 }
	on := uint32(0)
	if dark {
		on = 1
	}
	set(windows.DWMWA_USE_IMMERSIVE_DARK_MODE, on)
	set(windows.DWMWA_CAPTION_COLOR, rgb(back))
	set(windows.DWMWA_BORDER_COLOR, rgb(back))
	set(windows.DWMWA_TEXT_COLOR, rgb(ink))
}

func fatalDialog(msg string) {
	text, _ := windows.UTF16PtrFromString(msg)
	title, _ := windows.UTF16PtrFromString("Llamaboard-go")
	windows.MessageBox(0, text, title, windows.MB_OK|windows.MB_ICONERROR)
}
