package server

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/yniverz/flowbench/internal/store"
)

// me describes the signed-in user to the web UI.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id.ID, "email": id.Email, "admin": id.Admin, "env_admin": id.EnvAdmin, "multi_user": s.cfg.UserHeader != "", "chat": s.cfg.Ollama != nil,
	})
}

// userSummary is what admins may see about a user: activity metadata only – never prompts, settings or images.
type userSummary struct {
	ID         string         `json:"id"`
	Email      string         `json:"email"`
	Admin      bool           `json:"admin"`
	EnvAdmin   bool           `json:"env_admin"`
	FirstSeen  time.Time      `json:"first_seen"`
	LastSeen   time.Time      `json:"last_seen"`
	Runs       int            `json:"runs"`
	Done       int            `json:"done"`
	Failed     int            `json:"failed"`
	Active     int            `json:"active"`
	Images     int            `json:"images"`      // generated output files
	GenSeconds float64        `json:"gen_seconds"` // total generation time of finished runs
	AvgSeconds float64        `json:"avg_seconds"`
	LastRun    *time.Time     `json:"last_run,omitempty"`
	Library    int            `json:"library"` // uploaded/saved images
	DiskBytes  int64          `json:"disk_bytes"`
	Chats      int            `json:"chats"`     // number of prompt chats (never their content)
	Workflows  map[string]int `json:"workflows"` // runs per workflow
}

func runSeconds(run store.Run) float64 {
	if run.Started == nil || run.Finished == nil {
		return 0
	}
	return run.Finished.Sub(*run.Started).Seconds()
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	out := []userSummary{}
	for _, u := range s.st.Users.List() {
		sum := userSummary{
			ID: u.ID, Email: u.Email, Admin: s.isAdmin(u.ID), EnvAdmin: s.cfg.Admins[store.NormalizeIdentity(u.Email)],
			FirstSeen: u.FirstSeen, LastSeen: u.LastSeen, Workflows: map[string]int{},
		}
		if data, err := s.st.User(u.ID); err == nil {
			runs := data.Runs.List()
			sum.Runs = len(runs)
			for i, run := range runs {
				if i == 0 {
					c := run.Created
					sum.LastRun = &c
				}
				sum.Workflows[run.Workflow]++
				switch {
				case run.Status == store.StatusDone:
					sum.Done++
					sum.GenSeconds += runSeconds(run)
				case run.Active():
					sum.Active++
				default:
					sum.Failed++
				}
				sum.Images += len(run.Outputs)
			}
			if sum.Done > 0 {
				sum.AvgSeconds = sum.GenSeconds / float64(sum.Done)
			}
			sum.Library = len(data.Library.List())
			sum.Chats = data.Chats.Count()
			sum.DiskBytes = data.DiskUsage()
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	writeJSON(w, http.StatusOK, out)
}

// runMeta is one run as admins see it: when, which workflow, how long, how big – nothing about its content.
type runMeta struct {
	Created  time.Time    `json:"created"`
	Workflow string       `json:"workflow"`
	Status   string       `json:"status"`
	Seconds  float64      `json:"seconds"`
	Outputs  []outputMeta `json:"outputs"`
}

type outputMeta struct {
	Kind   string `json:"kind"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Bytes  int64  `json:"bytes"`
}

func (s *Server) userRuns(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("id")
	if _, ok := s.st.Users.Get(uid); !ok {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	data, err := s.st.User(uid)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out := []runMeta{}
	for _, run := range data.Runs.List() {
		m := runMeta{Created: run.Created, Workflow: run.Workflow, Status: run.Status, Seconds: runSeconds(run), Outputs: []outputMeta{}}
		for _, o := range run.Outputs {
			om := outputMeta{Kind: o.Kind, Width: o.Width, Height: o.Height}
			if fi, err := os.Stat(filepath.Join(data.Runs.Dir(run.ID), o.File)); err == nil {
				om.Bytes = fi.Size()
			}
			m.Outputs = append(m.Outputs, om)
		}
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Admin *bool `json:"admin"`
	}
	if err := readJSON(r, &body); err != nil || body.Admin == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`expected {"admin": true|false}`))
		return
	}
	uid := r.PathValue("id")
	u, ok := s.st.Users.Get(uid)
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	if uid == identityFrom(r).ID {
		writeErr(w, http.StatusBadRequest, errors.New("you cannot change your own role"))
		return
	}
	if s.cfg.Admins[store.NormalizeIdentity(u.Email)] {
		writeErr(w, http.StatusBadRequest, errors.New("this user is an admin through FLOWBENCH_ADMINS; change it there"))
		return
	}
	if _, err := s.st.Users.SetAdmin(uid, *body.Admin); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"admin": *body.Admin})
}
