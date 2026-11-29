// Package server is flowbench's HTTP API and web UI.
package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yniverz/flowbench/internal/comfy"
	"github.com/yniverz/flowbench/internal/ollama"
	"github.com/yniverz/flowbench/internal/store"
	"github.com/yniverz/flowbench/internal/workflow"
)

//go:embed web
var webFS embed.FS

// Config of the server.
type Config struct {
	Title    string
	ProxyKey string // if set, every request (except /healthz) needs header X-Flowbench-Key
	Version  string
	// UserHeader names the header the authenticating proxy puts the signed-in user's identity (email) into,
	// e.g. X-NetBird-User. Empty = single-user mode. Only trusted together with ProxyKey.
	UserHeader string
	Admins     map[string]bool // normalized identities that are always admins (FLOWBENCH_ADMINS)
	Ollama     *ollama.Client  // prompt chat; nil = off (FLOWBENCH_OLLAMA_URL)
	ChatModel  string          // default model of the prompt chat (FLOWBENCH_OLLAMA_MODEL); empty = largest one that sees images
}

// Server wires store, ComfyUI client and HTTP handlers.
type Server struct {
	cfg Config
	c   *comfy.Client
	st  *store.Store
	hub *hub
	run *runner
}

// New creates the server; call Start to begin following ComfyUI.
func New(cfg Config, c *comfy.Client, st *store.Store) *Server {
	h := newHub()
	s := &Server{cfg: cfg, c: c, st: st, hub: h, run: newRunner(c, st, h)}
	st.OnRun = func(uid string, r store.Run) { h.send(uid, "run", r) }
	return s
}

// Start follows ComfyUI's events until ctx ends.
func (s *Server) Start(ctx context.Context) { s.run.start(ctx) }

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) { s.hub.serve(w, r, identityFrom(r).ID) })
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("GET /api/users", adminOnly(s.listUsers))
	mux.HandleFunc("GET /api/users/{id}/runs", adminOnly(s.userRuns))
	mux.HandleFunc("PATCH /api/users/{id}", adminOnly(s.updateUser))
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("POST /api/interrupt", s.interrupt)

	mux.HandleFunc("GET /api/workflows", s.listWorkflows)
	mux.HandleFunc("POST /api/workflows", adminOnly(s.importWorkflows))
	mux.HandleFunc("POST /api/workflows/refresh", adminOnly(s.refreshWorkflows))
	mux.HandleFunc("GET /api/workflows/{name}", s.getWorkflow)
	mux.HandleFunc("PATCH /api/workflows/{name}", adminOnly(s.updateWorkflow))
	mux.HandleFunc("DELETE /api/workflows/{name}", adminOnly(s.deleteWorkflow))
	mux.HandleFunc("GET /api/workflows/{name}/fields", adminOnly(s.getFields))
	mux.HandleFunc("PUT /api/workflows/{name}/fields", adminOnly(s.putFields))
	mux.HandleFunc("GET /files/workflows/{name}", adminOnly(s.downloadWorkflow))

	mux.HandleFunc("GET /api/library", s.listLibrary)
	mux.HandleFunc("POST /api/library", s.uploadLibrary)
	mux.HandleFunc("PATCH /api/library/{id}", s.updateLibrary)
	mux.HandleFunc("DELETE /api/library/{id}", s.deleteLibrary)
	mux.HandleFunc("GET /files/library/{id}", s.libraryFile)
	mux.HandleFunc("GET /files/library/{id}/thumb", s.libraryThumb)

	mux.HandleFunc("GET /api/runs", s.listRuns)
	mux.HandleFunc("POST /api/runs", s.createRuns)
	mux.HandleFunc("GET /api/runs/{id}", s.getRun)
	mux.HandleFunc("PATCH /api/runs/{id}", s.updateRun)
	mux.HandleFunc("DELETE /api/runs/{id}", s.deleteRun)
	mux.HandleFunc("POST /api/runs/delete", s.deleteRuns)
	mux.HandleFunc("POST /api/runs/{id}/cancel", s.cancelRun)
	mux.HandleFunc("POST /api/runs/{id}/outputs/{n}/library", s.outputToLibrary)
	mux.HandleFunc("GET /files/runs/{id}/{file}", s.runFile)

	mux.HandleFunc("GET /api/chat/models", s.chatModels)
	mux.HandleFunc("GET /api/chat/status", s.chatStatus)
	mux.HandleFunc("GET /api/chats", s.listChats)
	mux.HandleFunc("POST /api/chats", s.createChat)
	mux.HandleFunc("GET /api/chats/{id}", s.getChat)
	mux.HandleFunc("PATCH /api/chats/{id}", s.updateChat)
	mux.HandleFunc("DELETE /api/chats/{id}", s.deleteChat)
	mux.HandleFunc("POST /api/chats/{id}/messages", s.chatSend)
	mux.HandleFunc("GET /api/chats/{id}/live", s.chatLive)
	mux.HandleFunc("POST /api/chats/{id}/stop", s.chatStop)
	mux.HandleFunc("POST /api/chats/{id}/messages/{n}/run", s.chatRunMessage)
	mux.HandleFunc("POST /api/chats/{id}/fork", s.forkChat)
	mux.HandleFunc("POST /api/chats/{id}/rewind", s.rewindChat)

	static, _ := fs.Sub(webFS, "web")
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := fs.ReadFile(static, "index.html")
		page := strings.ReplaceAll(string(b), "{{TITLE}}", htmlEscape(s.cfg.Title))
		page = strings.ReplaceAll(page, "{{VERSION}}", htmlEscape(s.cfg.Version))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(page))
	})
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	return s.middleware(mux)
}

// ud is the signed-in user's private data.
func ud(r *http.Request) *store.UserData { return identityFrom(r).Data }

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace(s)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if r.URL.Path != "/healthz" && !s.checkProxyKey(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
		default:
			// a custom header cannot be sent cross-site without a CORS preflight, which we never allow
			if r.Header.Get("X-Flowbench") != "1" {
				http.Error(w, "missing X-Flowbench header", http.StatusForbidden)
				return
			}
		}
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		s.withIdentity(next).ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	if errors.Is(err, store.ErrNotFound) {
		code = http.StatusNotFound
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<20))
	dec.UseNumber()
	return dec.Decode(v)
}

// ---- status ----

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	out := map[string]any{"title": s.cfg.Title, "version": s.cfg.Version, "connected": s.c.Connected()}
	if st, err := s.c.SystemStats(ctx); err == nil {
		out["comfyui_version"] = st.System.ComfyUIVersion
		if len(st.Devices) > 0 {
			d := st.Devices[0]
			out["gpu"] = map[string]any{"name": d.Name, "vram_total": d.VRAMTotal, "vram_free": d.VRAMFree}
		}
	} else {
		out["error"] = err.Error()
	}
	if q, err := s.c.Queue(ctx); err == nil {
		out["queue_running"] = len(q.Running)
		out["queue_pending"] = len(q.Pending)
	}
	writeJSON(w, http.StatusOK, out)
}

// interrupt stops the image ComfyUI is working on – the user's own, or anyone's for admins.
func (s *Server) interrupt(w http.ResponseWriter, r *http.Request) {
	id := identityFrom(r)
	promptID, owner, err := s.run.runningOwner(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if promptID == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "idle": true})
		return
	}
	if owner != id.ID && !id.Admin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "ComfyUI is working on someone else's image right now"})
		return
	}
	if err := s.c.Interrupt(r.Context(), promptID); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- workflows ----

func (s *Server) objectInfo(ctx context.Context) map[string]*comfy.NodeInfo {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, err := s.c.ObjectInfo(ctx, false)
	if err != nil {
		slog.Warn("object_info unavailable", "err", err)
	}
	return info
}

func (s *Server) loadWorkflow(ctx context.Context, name string) (*workflow.Workflow, map[string]*comfy.NodeInfo, error) {
	data, err := s.st.ReadWorkflow(name)
	if err != nil {
		return nil, nil, err
	}
	g, err := workflow.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	info := s.objectInfo(ctx)
	return workflow.Analyze(name, g, info), info, nil
}

type workflowJSON struct {
	*workflow.Workflow
	Modified time.Time `json:"modified"`
	Comfy    bool      `json:"comfy_info"` // false: ComfyUI unreachable, types guessed
	Disabled bool      `json:"disabled"`   // deactivated: hidden from the Generate form, no new runs
}

func (s *Server) listWorkflows(w http.ResponseWriter, r *http.Request) {
	files, err := s.st.Workflows()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	info := s.objectInfo(r.Context())
	disabled := s.st.DisabledWorkflows()
	admin := identityFrom(r).Admin
	out := []workflowJSON{}
	for _, f := range files {
		if disabled[f.Name] && !admin {
			continue // only admins see deactivated workflows (on the Workflows page)
		}
		data, err := s.st.ReadWorkflow(f.Name)
		if err != nil {
			continue
		}
		g, err := workflow.Parse(data)
		var wf *workflow.Workflow
		if err != nil {
			wf = &workflow.Workflow{Name: f.Name, Inputs: []workflow.Input{}, Outputs: []string{}, Warnings: []string{}, Errors: []string{err.Error()}}
		} else {
			wf = workflow.Analyze(f.Name, g, info)
		}
		out = append(out, workflowJSON{Workflow: wf, Modified: f.Modified, Comfy: info != nil, Disabled: disabled[f.Name]})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) refreshWorkflows(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.c.ObjectInfo(ctx, true); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	s.listWorkflows(w, r)
}

func (s *Server) getWorkflow(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	disabled := s.st.WorkflowDisabled(name)
	if disabled && !identityFrom(r).Admin {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	wf, info, err := s.loadWorkflow(r.Context(), name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, workflowJSON{Workflow: wf, Comfy: info != nil, Disabled: disabled})
}

func (s *Server) importWorkflows(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	type item struct {
		data []byte
		name string
	}
	var items []item
	if text := strings.TrimSpace(r.FormValue("text")); text != "" {
		items = append(items, item{[]byte(text), r.FormValue("name")})
	}
	for _, fh := range r.MultipartForm.File["file"] {
		f, err := fh.Open()
		if err != nil {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, 64<<20))
		f.Close()
		if err != nil {
			continue
		}
		name := fh.Filename
		if len(r.MultipartForm.File["file"]) == 1 && r.FormValue("name") != "" {
			name = r.FormValue("name")
		}
		items = append(items, item{b, name})
	}
	if len(items) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("no file or text given"))
		return
	}
	info := s.objectInfo(r.Context())
	var added []workflowJSON
	var errs []string
	for _, it := range items {
		data := it.data
		if workflow.IsPNG(data) {
			p, err := workflow.PromptFromPNG(data)
			if err != nil {
				errs = append(errs, it.name+": "+err.Error())
				continue
			}
			data = p
		}
		g, err := workflow.Parse(data)
		if err != nil {
			errs = append(errs, it.name+": "+err.Error())
			continue
		}
		name := s.st.FreeWorkflowName(store.CleanWorkflowName(it.name))
		b, _ := g.Marshal()
		if err := s.st.WriteWorkflow(name, b); err != nil {
			errs = append(errs, it.name+": "+err.Error())
			continue
		}
		added = append(added, workflowJSON{Workflow: workflow.Analyze(name, g, info), Modified: time.Now(), Comfy: info != nil})
	}
	code := http.StatusOK
	if len(added) == 0 {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]any{"added": added, "errors": errs, "error": strings.Join(errs, "; ")})
}

// updateWorkflow renames a workflow ({"name": …}) and/or (de)activates it ({"disabled": true|false}).
func (s *Server) updateWorkflow(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Disabled *bool  `json:"disabled"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	old := r.PathValue("name")
	data, err := s.st.ReadWorkflow(old)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	name := old
	if body.Name != "" {
		if name = store.CleanWorkflowName(body.Name + ".json"); name != old {
			name = s.st.FreeWorkflowName(name)
			wasOff := s.st.WorkflowDisabled(old)
			if err := s.st.WriteWorkflow(name, data); err != nil {
				writeErr(w, http.StatusBadRequest, err)
				return
			}
			_ = s.st.TrashWorkflow(old)
			if wasOff {
				_ = s.st.SetWorkflowDisabled(name, true)
			}
		}
	}
	if body.Disabled != nil {
		if err := s.st.SetWorkflowDisabled(name, *body.Disabled); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "disabled": s.st.WorkflowDisabled(name)})
}

func (s *Server) deleteWorkflow(w http.ResponseWriter, r *http.Request) {
	if err := s.st.TrashWorkflow(r.PathValue("name")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) downloadWorkflow(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	data, err := s.st.ReadWorkflow(name)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".json"}))
	_, _ = w.Write(data)
}

func (s *Server) getFields(w http.ResponseWriter, r *http.Request) {
	data, err := s.st.ReadWorkflow(r.PathValue("name"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	g, err := workflow.Parse(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, workflow.Fields(g, s.objectInfo(r.Context())))
}

func (s *Server) putFields(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Fields []workflow.Field `json:"fields"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	data, err := s.st.ReadWorkflow(name)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	g, err := workflow.Parse(data)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := workflow.SetFields(g, body.Fields); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	b, _ := g.Marshal()
	if err := s.st.WriteWorkflow(name, b); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	info := s.objectInfo(r.Context())
	writeJSON(w, http.StatusOK, workflowJSON{Workflow: workflow.Analyze(name, g, info), Modified: time.Now(), Comfy: info != nil})
}

// ---- library ----

func (s *Server) listLibrary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ud(r).Library.List())
}

func (s *Server) uploadLibrary(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<30)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	defer r.MultipartForm.RemoveAll()
	set := r.FormValue("set")
	var added []*store.Image
	var errs []string
	for _, fh := range r.MultipartForm.File["file"] {
		f, err := fh.Open()
		if err != nil {
			errs = append(errs, fh.Filename+": "+err.Error())
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, 100<<20))
		f.Close()
		if err != nil {
			errs = append(errs, fh.Filename+": "+err.Error())
			continue
		}
		im, err := ud(r).Library.Add(fh.Filename, set, b, "")
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		added = append(added, im)
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": added, "errors": errs})
}

func (s *Server) updateLibrary(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
		Set  *string `json:"set"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	im, err := ud(r).Library.Update(r.PathValue("id"), body.Name, body.Set)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, im)
}

func (s *Server) deleteLibrary(w http.ResponseWriter, r *http.Request) {
	if err := ud(r).Library.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) libraryFile(w http.ResponseWriter, r *http.Request) {
	im, err := ud(r).Library.Get(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	serveImmutable(w, r, ud(r).Library.Path(im))
}

func (s *Server) libraryThumb(w http.ResponseWriter, r *http.Request) {
	im, err := ud(r).Library.Get(r.PathValue("id"))
	if err != nil || im.Kind != "image" {
		http.NotFound(w, r) // audio files have no thumbnail
		return
	}
	p := ud(r).Library.ThumbPath(im.ID)
	if _, err := os.Stat(p); err != nil {
		p = ud(r).Library.Path(im)
	}
	serveImmutable(w, r, p)
}

func serveImmutable(w http.ResponseWriter, r *http.Request, path string) {
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeFile(w, r, path)
}

// ---- runs ----

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	runs := ud(r).Runs.List()
	if wf := r.URL.Query().Get("workflow"); wf != "" {
		filtered := runs[:0]
		for _, run := range runs {
			if run.Workflow == wf {
				filtered = append(filtered, run)
			}
		}
		runs = filtered
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit > 0 && len(runs) > limit {
		runs = runs[:limit]
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *Server) createRuns(w http.ResponseWriter, r *http.Request) {
	var req submitRequest
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if s.st.WorkflowDisabled(req.Workflow) {
		writeErr(w, http.StatusConflict, fmt.Errorf("workflow %q is deactivated", req.Workflow))
		return
	}
	wf, info, err := s.loadWorkflow(r.Context(), req.Workflow)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	runs, err := s.run.submit(r.Context(), ud(r), wf, req, info)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "runs": runs})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	run, ok := ud(r).Runs.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) updateRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note    *string `json:"note"`
		Starred *bool   `json:"starred"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	run, ok := ud(r).Runs.Update(r.PathValue("id"), true, func(x *store.Run) {
		if body.Note != nil {
			x.Note = strings.TrimSpace(*body.Note)
		}
		if body.Starred != nil {
			x.Starred = *body.Starred
		}
	})
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// removeRun deletes one of the signed-in user's runs (cancelling it first if it is still active).
func (s *Server) removeRun(r *http.Request, id string) error {
	run, ok := ud(r).Runs.Get(id)
	if !ok {
		return store.ErrNotFound
	}
	if run.Active() {
		_ = s.run.cancel(r.Context(), ud(r), run)
	}
	if err := ud(r).Runs.Delete(id); err != nil {
		return err
	}
	s.hub.send(identityFrom(r).ID, "run_deleted", map[string]string{"id": id})
	return nil
}

func (s *Server) deleteRun(w http.ResponseWriter, r *http.Request) {
	if err := s.removeRun(r, r.PathValue("id")); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// deleteRuns deletes several runs at once: {"ids": [...]} → {"deleted": [...], "errors": [...]}.
func (s *Server) deleteRuns(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body.IDs) > 1000 {
		writeErr(w, http.StatusBadRequest, errors.New("at most 1000 runs at once"))
		return
	}
	deleted, errs := []string{}, []string{}
	for _, id := range body.IDs {
		if err := s.removeRun(r, id); err != nil {
			errs = append(errs, id+": "+err.Error())
			continue
		}
		deleted = append(deleted, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted, "errors": errs})
}

func (s *Server) cancelRun(w http.ResponseWriter, r *http.Request) {
	run, ok := ud(r).Runs.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	if err := s.run.cancel(r.Context(), ud(r), run); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) outputToLibrary(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, ok := ud(r).Runs.Get(id)
	n, err := strconv.Atoi(r.PathValue("n"))
	if !ok || err != nil || n < 0 || n >= len(run.Outputs) {
		writeErr(w, http.StatusNotFound, store.ErrNotFound)
		return
	}
	var body struct {
		Set string `json:"set"`
	}
	_ = readJSON(r, &body)
	o := run.Outputs[n]
	data, err := os.ReadFile(filepath.Join(ud(r).Runs.Dir(id), o.File))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	im, err := ud(r).Library.Add(run.Workflow+"-"+id+"-"+o.File, body.Set, data, "run:"+id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, im)
}

var runFileRe = regexp.MustCompile(`^(out-[0-9]+(\.thumb)?\.[A-Za-z0-9]{1,5}|prompt\.json)$`)

func (s *Server) runFile(w http.ResponseWriter, r *http.Request) {
	id, file := r.PathValue("id"), r.PathValue("file")
	if !store.ValidRunID(id) || !runFileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(ud(r).Runs.Dir(id), file)
	if file == "prompt.json" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": id + "-prompt.json"}))
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, p)
		return
	}
	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": id + "-" + file}))
	}
	serveImmutable(w, r, p)
}
