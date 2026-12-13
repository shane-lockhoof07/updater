// Package api is the updater's HTTP interface, for apps and an unattended
// deploy job. It has no pages and belongs on a private network.
package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"app-updater/internal/config"
	"app-updater/internal/engine"
	"app-updater/internal/store"
)

type Server struct {
	Engine  *engine.Engine
	Config  *config.Config
	Version string
}

// caller is who the token belongs to: one app, or the automation.
type caller struct {
	app        *config.App
	automation bool
}

// may: an app sees itself; the automation sees the apps that allow it.
func (c caller) may(a *config.App) bool {
	return a != nil && (c.app == a || c.automation && a.Automation)
}

func (s *Server) caller(r *http.Request) (caller, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return caller{}, false
	}
	sum := sha256.Sum256([]byte(tok))
	got := []byte(hex.EncodeToString(sum[:]))
	var c caller
	found := false
	for _, a := range s.Config.Apps {
		if subtle.ConstantTimeCompare(got, []byte(a.TokenSHA256)) == 1 {
			c, found = caller{app: a}, true
		}
	}
	if h := s.Config.AutomationTokenSHA256; h != "" && subtle.ConstantTimeCompare(got, []byte(h)) == 1 {
		c, found = caller{automation: true}, true
	}
	return c, found
}

type problem struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		answer(w, 200, map[string]string{"status": "ok", "version": s.Version})
	})
	handle := func(pattern string, f func(w http.ResponseWriter, r *http.Request, c caller)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			c, ok := s.caller(r)
			if !ok {
				answer(w, 401, problem{"unknown token", "unauthorized"})
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			f(w, r, c)
		})
	}
	// An app asks about itself; it doesn't say who it is.
	handle("GET /v1/app", func(w http.ResponseWriter, r *http.Request, c caller) { s.status(w, r, c.app) })
	handle("POST /v1/app/update", func(w http.ResponseWriter, r *http.Request, c caller) {
		var in struct {
			To string `json:"to"`
		}
		if c.app == nil {
			notFound(w)
		} else if body(w, r, &in) {
			s.submit(w, r, c.app, engine.Request{To: in.To})
		}
	})
	handle("GET /v1/apps/{name}", func(w http.ResponseWriter, r *http.Request, c caller) {
		a := s.Config.App(r.PathValue("name"))
		if !c.may(a) {
			a = nil
		}
		s.status(w, r, a)
	})
	handle("POST /v1/apps/{name}/update", s.automated)
	handle("GET /v1/jobs/{id}", s.job)
	handle("GET /v1/holds", s.holds)
	handle("PUT /v1/apps/{name}/hold/revert-pr", s.revertPR)
	return mux
}

func (s *Server) job(w http.ResponseWriter, r *http.Request, c caller) {
	j, err := s.Engine.Store.Job(r.PathValue("id"))
	switch {
	case err != nil:
		internal(w, err)
	case j == nil || !c.may(s.Config.App(j.App)):
		notFound(w)
	default:
		answer(w, 200, j)
	}
}

func (s *Server) holds(w http.ResponseWriter, r *http.Request, c caller) {
	out := []*store.Hold{}
	for _, a := range s.Config.Apps {
		if !c.may(a) {
			continue
		}
		h, err := s.Engine.Store.Hold(a.Name)
		if err != nil {
			internal(w, err)
			return
		}
		if h != nil {
			out = append(out, h)
		}
	}
	answer(w, 200, out)
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// isPR: these links are shown to people, so they must lead to the app's repo.
func isPR(a *config.App, s string) bool {
	n, ok := strings.CutPrefix(s, "https://github.com/"+a.Repo+"/pull/")
	return ok && len(n) > 0 && len(n) < 10 && strings.Trim(n, "0123456789") == ""
}

func (s *Server) automated(w http.ResponseWriter, r *http.Request, c caller) {
	a := s.Config.App(r.PathValue("name"))
	if !c.automation || !c.may(a) {
		notFound(w)
		return
	}
	var in struct {
		To       string     `json:"to"`
		PR       string     `json:"pr"`
		MergeSHA string     `json:"merge_sha"`
		NotAfter *time.Time `json:"not_after"`
	}
	if !body(w, r, &in) {
		return
	}
	if in.PR != "" && !isPR(a, in.PR) || in.MergeSHA != "" && !shaRE.MatchString(in.MergeSHA) {
		answer(w, 400, problem{"pr or merge_sha is not valid", "bad-request"})
		return
	}
	s.submit(w, r, a, engine.Request{To: in.To, Automated: true, PR: in.PR, MergeSHA: in.MergeSHA, NotAfter: in.NotAfter})
}

func (s *Server) revertPR(w http.ResponseWriter, r *http.Request, c caller) {
	a := s.Config.App(r.PathValue("name"))
	if !c.automation || !c.may(a) {
		notFound(w)
		return
	}
	var in struct {
		PR string `json:"revert_pr"`
	}
	if !body(w, r, &in) {
		return
	}
	if !isPR(a, in.PR) {
		answer(w, 400, problem{"revert_pr is not a pull request of this app", "bad-request"})
		return
	}
	h, err := s.Engine.Store.Hold(a.Name)
	if err == nil && h == nil {
		answer(w, 409, problem{"the app isn't on hold", "not-held"})
		return
	}
	if err == nil {
		h.Revert = in.PR
		err = s.Engine.Store.SetHold(h)
	}
	if err != nil {
		internal(w, err)
		return
	}
	answer(w, 200, h)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, a *config.App) {
	if a == nil {
		notFound(w)
		return
	}
	st, err := s.Engine.Status(r.Context(), a)
	if err != nil {
		internal(w, err)
		return
	}
	answer(w, 200, st)
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request, a *config.App, req engine.Request) {
	j, err := s.Engine.Submit(r.Context(), a, req)
	var no *engine.Refused
	switch {
	case errors.As(err, &no):
		answer(w, 409, problem{no.Msg, no.Code})
	case err != nil:
		internal(w, err)
	default:
		answer(w, 202, j)
	}
}

func body(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if err == nil {
		if _, e := d.Token(); e != io.EOF {
			err = errors.New("more than one value")
		}
	}
	if err != nil {
		answer(w, 400, problem{"unreadable request: " + err.Error(), "bad-request"})
	}
	return err == nil
}

func notFound(w http.ResponseWriter) { answer(w, 404, problem{"not found", "not-found"}) }

func internal(w http.ResponseWriter, err error) {
	log.Printf("api: %v", err)
	answer(w, 502, problem{"the updater can't do that right now; its log says why", "unavailable"})
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
