// The native window: serves the UI from memory, so no network port is opened.
package main

import (
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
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
		Mac:   application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true},
		Linux: application.LinuxOptions{ProgramName: "llamaboard-go"},
		OnShutdown: func() {
			s.launch.Close()
			s.agents.procs.KillAll()
		},
	})
	black := application.NewRGBPtr(0, 0, 0)
	ink := application.NewRGBPtr(0xF0, 0xF0, 0xF2)
	theme := &application.WindowTheme{BorderColour: black, TitleBarColour: black, TitleTextColour: ink}
	d.win = d.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: "Llamaboard-go", Width: 1280, Height: 800, MinWidth: 420, MinHeight: 480,
		BackgroundColour: application.NewRGB(0, 0, 0),
		URL:              "/#token=" + token,
		Windows: application.WindowsWindow{Theme: application.Dark,
			CustomTheme: application.ThemeSettings{DarkModeActive: theme, DarkModeInactive: theme}},
		Mac: application.MacWindow{Appearance: application.NSAppearanceNameDarkAqua},
	})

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
	s.mcp.Start(s.cfg.MCP)
	go s.telemetryLoop()
	go s.launch.Connect(s)
	if err := d.app.Run(); err != nil {
		fatal(err)
	}
}
