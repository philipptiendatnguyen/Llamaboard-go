// Endpoints the page uses to reach native features of the window.
package main

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
	s.ws.Store(newWorkspace(s.home, abs))
	return updateState(s.home, func(st *appState) {
		st.Project = abs
		st.Recent = append([]string{abs}, slices.DeleteFunc(st.Recent, func(p string) bool { return p == abs })...)
		st.Recent = st.Recent[:min(len(st.Recent), 12)]
	})
}

// recent are the projects the window can switch to: folders the user has opened before and that still exist.
func (s *Server) recent() []string {
	if s.shell == nil {
		return []string{}
	}
	return slices.DeleteFunc(append([]string{}, loadState(s.home).Recent...), func(p string) bool {
		fi, err := os.Stat(p)
		return p == s.project() || err != nil || !fi.IsDir()
	})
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
	known := func(path string) error {
		if !slices.Contains(s.recent(), path) {
			return errors.New("open this folder with the folder dialog first")
		}
		return nil
	}
	m.HandleFunc("GET /api/projects", api(func(r *http.Request) (any, error) { return s.recent(), nil }))
	m.HandleFunc("GET /api/projects/chats", api(func(r *http.Request) (any, error) {
		path := r.URL.Query().Get("path")
		if err := known(path); err != nil {
			return nil, err
		}
		list, err := storeOf(s.home, path).List()
		list = slices.DeleteFunc(list, func(m Meta) bool { return m.Job != nil })
		return list[:min(len(list), 50)], err
	}))
	route("/api/project", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		if err := known(in.Name); err != nil {
			return nil, err
		}
		return nil, s.setProject(in.Name)
	})
	route("/api/open", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		u, err := url.Parse(in.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, errors.New("only https links are opened")
		}
		return nil, s.shell.OpenURL(u.String())
	})
	m.HandleFunc("POST /api/window", api(func(r *http.Request) (any, error) {
		if s.shell == nil {
			return nil, errNoShell
		}
		in, err := body[struct{ Dark bool }](r)
		if err == nil {
			s.shell.Theme(in.Dark)
		}
		return nil, err
	}))
	route("/api/save", func(in struct{ Kind, URL, Name, Content string }) (any, error) {
		return nil, s.shell.Save(filepath.Base(in.Name), []byte(in.Content))
	})
}
