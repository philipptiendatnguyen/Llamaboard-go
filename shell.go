// Endpoints the page uses to reach native features of the window.
package main

import (
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
)

var errNoShell = errors.New("only available in the desktop app")

// setProject moves the agent to another folder; running sessions must finish first.
func (s *Server) setProject(dir string) error {
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if s.agents.AnyRunning() {
		return errBusy
	}
	// shortcut: unsynchronised swap; only this user-initiated dialog changes it, while nothing runs.
	s.project, s.store = abs, NewStore(filepath.Join(s.home, "projects", slug(abs)), abs)
	st := loadState(s.home)
	st.Project = abs
	return saveState(s.home, st)
}

func (s *Server) shellRoutes(m *http.ServeMux) {
	route := func(path string, f func(in struct{ Kind, URL, Name, Content string }) (any, error)) {
		m.HandleFunc("POST "+path, api(func(r *http.Request) (any, error) {
			if s.shell == nil {
				return nil, errNoShell
			}
			in, err := body[struct{ Kind, URL, Name, Content string }](r)
			if err != nil {
				return nil, err
			}
			return f(in)
		}))
	}
	route("/api/pick", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		path, err := s.shell.Pick(in.Kind)
		if err != nil || path == "" {
			return map[string]string{"path": ""}, err
		}
		if in.Kind == "project" {
			err = s.setProject(path)
		}
		return map[string]string{"path": path}, err
	})
	route("/api/open", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		u, err := url.Parse(in.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, errors.New("only https links are opened")
		}
		return nil, s.shell.OpenURL(u.String())
	})
	route("/api/save", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		return nil, s.shell.Save(filepath.Base(in.Name), []byte(in.Content))
	})
}
