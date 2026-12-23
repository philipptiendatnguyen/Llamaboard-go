// The native window: serves the UI from memory, so no network port is opened.
package main

import (
	"bytes"
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed build/appicon.png
var appIcon []byte

type desktop struct {
	app *application.App
	win *application.WebviewWindow
}

func (d *desktop) Pick(kind string) (string, error) {
	dir := kind != "file"
	title := map[string]string{"file": "Select llama-server", "dir": "Select models folder", "project": "Open project folder"}[kind]
	return d.app.Dialog.OpenFile().SetTitle(title).CanChooseFiles(!dir).CanChooseDirectories(dir).PromptForSingleSelection()
}

func (d *desktop) Save(name string, data []byte) error {
	path, err := d.app.Dialog.SaveFile().SetFilename(name).PromptForSingleSelection()
	if err != nil || path == "" {
		return err
	}
	return writeAtomic(path, data, 0o600)
}

func (d *desktop) OpenURL(url string) error { return d.app.Browser.OpenURL(url) }

func (d *desktop) OpenDir(path string) error { return d.app.Env.OpenFileManager(path, false) }

// frame returns the colours around the page: --bg and --ink of style.css.
func frame(dark bool) (back, ink [3]uint8) {
	if dark {
		return [3]uint8{0, 0, 0}, [3]uint8{0xF5, 0xF5, 0xF7}
	}
	return [3]uint8{0xFF, 0xFF, 0xFF}, [3]uint8{0x1D, 0x1D, 0x1F}
}

func (d *desktop) Theme(dark bool) {
	back, ink := frame(dark)
	d.win.SetBackgroundColour(application.NewRGB(back[0], back[1], back[2]))
	paintFrame(d.win.NativeWindow(), dark, back, ink)
}

func (d *desktop) show() {
	d.win.Show()
	d.win.UnMinimise()
	d.win.Focus()
}

func runDesktop(upstream, project string) {
	if msg := webviewMissing(); msg != "" {
		fatalDialog(msg)
		os.Exit(1)
	}
	fatal := func(err error) {
		fatalDialog(err.Error())
		log.Fatal(err)
	}
	token := randID(16) // fresh on every launch and never written to disk
	s, err := newServer("127.0.0.1:0", token, upstream, project)
	if err != nil {
		fatal(err)
	}
	if project == "" { // the working directory of a double-clicked app is arbitrary
		dir := loadState(s.home).Project
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			home, _ := os.UserHomeDir()
			dir = filepath.Join(home, "Llamaboard")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				fatal(err)
			}
		}
		if err := s.setProject(dir); err != nil {
			fatal(err)
		}
	}

	d := &desktop{}
	s.shell = d
	handler := s.handler()
	d.app = application.New(application.Options{
		Name: "Llamaboard-go",
		Icon: appIcon,
		Assets: application.AssetOptions{
			Handler: handler, DisableLogging: true,
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               "io.github.philipptiendatnguyen.llamaboard",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { d.show() },
		},
		Windows: application.WindowsOptions{WebviewUserDataPath: webviewDir(s.home), AdditionalBrowserArgs: viewArgs(hardware()),
			EnabledFeatures: []string{"NetworkServiceInProcess2"}},
		Mac:   application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true},
		Linux: application.LinuxOptions{ProgramName: "llamaboard-go"},
		OnShutdown: func() {
			s.close()
		},
	})
	dark, look := true, application.NSAppearanceNameDarkAqua
	switch s.prefs.text("theme") {
	case "light":
		dark, look = false, application.NSAppearanceNameAqua
	case "system":
		dark, look = d.app.Env.IsDarkMode(), application.DefaultAppearance
	}
	back, ink := frame(dark)
	bar, text := application.NewRGBPtr(back[0], back[1], back[2]), application.NewRGBPtr(ink[0], ink[1], ink[2])
	colours := &application.WindowTheme{BorderColour: bar, TitleBarColour: bar, TitleTextColour: text}
	theme := map[bool]application.Theme{true: application.Dark, false: application.Light}[dark]
	d.win = d.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Llamaboard-go", Width: 1280, Height: 800, MinWidth: 420, MinHeight: 480,
		BackgroundColour: application.NewRGB(back[0], back[1], back[2]),
		URL:              "/#token=" + token,
		Windows: application.WindowsWindow{Theme: theme, CustomTheme: application.ThemeSettings{
			DarkModeActive: colours, DarkModeInactive: colours, LightModeActive: colours, LightModeInactive: colours}},
		Mac: application.MacWindow{Appearance: look},
	})
	hide := func(hidden bool) func(*application.WindowEvent) {
		return func(*application.WindowEvent) {
			if s.hidden.Swap(hidden) == hidden {
				return
			}
			s.bus.Emit("", "window", map[string]bool{"hidden": hidden})
			s.Poke()
		}
	}
	for _, e := range []events.WindowEventType{events.Common.WindowMinimise, events.Common.WindowHide} {
		d.win.OnWindowEvent(e, hide(true))
	}
	for _, e := range []events.WindowEventType{events.Common.WindowUnMinimise, events.Common.WindowRestore, events.Common.WindowShow,
		events.Common.WindowMaximise, events.Common.WindowFocus} {
		d.win.OnWindowEvent(e, hide(false))
	}

	menu := d.app.NewMenu()
	menu.Add("Show").OnClick(func(*application.Context) { d.show() })
	stop := menu.Add("Stop Server").SetEnabled(false) // only a server this app started can be stopped
	stop.OnClick(func(*application.Context) {
		s.launch.Stop()
		s.launch.set("setup", "server stopped")
	})
	menu.AddSeparator()
	menu.Add("Quit").OnClick(func(*application.Context) { d.app.Quit() })
	tray := d.app.SystemTray.New()
	tray.SetIcon(appIcon).SetMenu(menu).SetTooltip("Llamaboard-go")
	if runtime.GOOS != "darwin" {
		tray.OnClick(d.show)
	}

	s.launch.notify = func(st LaunchStatus) {
		stop.SetEnabled(st.Managed)
		s.bus.Emit("", "launch", st)
	}
	go func() { // the asset server cannot stream, so events cross the window bridge instead
		for {
			events, cancel := s.bus.Subscribe()
			for j := range events {
				d.app.Event.Emit("llamaboard", strings.ToValidUTF8(string(batch(j, events)), "\uFFFD"))
				time.Sleep(16 * time.Millisecond) // one IPC call per frame, however fast tokens arrive
			}
			cancel() // dropped for falling behind; subscribe again
		}
	}()
	var front atomic.Bool
	d.win.OnWindowEvent(events.Common.WindowFocus, func(*application.WindowEvent) { front.Store(true) })
	d.win.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) { front.Store(false) })
	s.bus.tap(func(_, typ string, data []byte) { // the taskbar shows that something waits or is done
		if !front.Load() && (typ == "approval" || typ == "ask" || typ == "schedule" || typ == "status" && !bytes.Contains(data, []byte(`"running":true`))) {
			go d.win.Flash(true)
		}
	})
	s.open()
	go s.telemetryLoop()
	go s.updateLoop()
	if s.up() == s.eps.local() { // another server was chosen last time: leave llama-server alone
		go s.launch.Connect(s)
	}
	if err := d.app.Run(); err != nil {
		fatal(err)
	}
}
