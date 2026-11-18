// Package server is the orchestrator's HTTP API (docs: README, "HTTP API"):
//
//	POST /uploads[?filename=NAME]   tar / tar.gz archive, or raw file bytes -> upload_id
//	POST /tasks                     {"prompt", "profile", "policy", "model", "thinking",
//	                                 "provider", "repo", "upload_id"} -> 202 {"id", ...}
//	POST /tasks/<id>/review         re-validate a finished task
//	GET  /health, /config, /tasks/<id>, /tasks/<id>/{output.tar.gz,changes,patch,
//	     artifacts.tar.gz,events}
//
// Bad input is a 400, anything unexpected a 500 JSON; the connection is never just dropped.
package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/ToQuyThanh/tqt-safety-agent/internal/config"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/fsx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/jsonx"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/openshell"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/status"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/task"
	"github.com/ToQuyThanh/tqt-safety-agent/internal/taskerr"
)

var taskFields = []string{"prompt", "profile", "policy", "model", "thinking", "provider", "repo", "upload_id"}

// Server serves the API; tasks run in goroutines bound to Ctx.
type Server struct {
	Svc *task.Service
	Ctx context.Context
	wg  sync.WaitGroup
}

// Wait blocks until every task goroutine has returned.
func (s *Server) Wait() { s.wg.Wait() }

func (s *Server) spawn(f func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

type respWriter struct {
	http.ResponseWriter
	sent bool
}

func (w *respWriter) WriteHeader(code int) {
	w.sent = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	w.sent = true
	return w.ResponseWriter.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	data, err := jsonx.Compact(body)
	if err != nil {
		code, data = 500, []byte(`{"error": "internal error: encoding"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// ServeHTTP routes one request.
func (s *Server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := &respWriter{ResponseWriter: rw}
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		switch r.Method {
		case http.MethodPost:
			return s.post(w, r)
		case http.MethodGet:
			return s.get(w, r)
		}
		writeJSON(w, 501, map[string]any{"error": "unsupported method"})
		return nil
	}()
	if err == nil {
		return
	}
	// An unread request body would desync keep-alive, so close.
	w.Header().Set("Connection", "close")
	if w.sent { // headers already sent (streamed download): just close
		return
	}
	if taskerr.Is(err) {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	fmt.Fprintf(os.Stderr, "internal error: %s %s: %v\n", r.Method, r.URL.Path, err)
	writeJSON(w, 500, map[string]any{"error": fmt.Sprintf("internal error: %T", err)})
}

func parts(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }

func body(r *http.Request) (map[string]any, error) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		data = []byte("{}")
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, taskerr.New("invalid JSON body: %v", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, taskerr.New("body must be a JSON object")
	}
	for _, k := range taskFields {
		if val, ok := m[k]; ok && val != nil {
			if _, isStr := val.(string); !isStr {
				return nil, taskerr.New("%s must be a string", k)
			}
		}
	}
	return m, nil
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func (s *Server) post(w http.ResponseWriter, r *http.Request) error {
	if r.ContentLength < 0 && r.Header.Get("Content-Length") == "" {
		r.ContentLength = 0
	}
	length := r.ContentLength
	switch r.URL.Path {
	case "/uploads":
		var warnings []string
		id, err := s.Svc.SaveUpload(io.LimitReader(r.Body, length), length, r.URL.Query().Get("filename"), &warnings)
		if err != nil {
			return err
		}
		out := map[string]any{"upload_id": id}
		if len(warnings) > 0 {
			out["warnings"] = warnings
		}
		writeJSON(w, 201, out)
		return nil
	case "/tasks":
		b, err := body(r)
		if err != nil {
			return err
		}
		opts, err := s.Svc.Cfg.ResolveOptions(str(b, "profile"), str(b, "policy"), str(b, "model"), str(b, "thinking"), str(b, "provider"))
		if err != nil {
			return err
		}
		prompt, repo := str(b, "prompt"), str(b, "repo")
		id, err := s.Svc.NewTask(prompt, opts, repo, str(b, "upload_id"), "run", "")
		if err != nil {
			return err
		}
		s.spawn(func() { _, _ = s.Svc.RunTask(s.Ctx, id, prompt, opts, repo, "") })
		out := opts.Map()
		out["id"] = id
		writeJSON(w, 202, out)
		return nil
	}
	p := parts(r.URL.Path)
	if len(p) == 3 && p[0] == "tasks" && p[2] == "review" {
		b, err := body(r)
		if err != nil {
			return err
		}
		profile := str(b, "profile")
		if profile == "" {
			profile = s.Svc.Cfg.ReviewProfile
		}
		opts, err := s.Svc.Cfg.ResolveOptions(profile, str(b, "policy"), str(b, "model"), str(b, "thinking"), str(b, "provider"))
		if err != nil {
			return err
		}
		id, material, prompt, err := s.Svc.NewReview(p[1], opts, "")
		if err != nil {
			return err
		}
		s.spawn(func() { _, _ = s.Svc.RunTask(s.Ctx, id, prompt, opts, "", material) })
		out := opts.Map()
		out["id"], out["review_of"] = id, p[1]
		writeJSON(w, 202, out)
		return nil
	}
	w.Header().Set("Connection", "close") // body not read
	writeJSON(w, 404, map[string]any{"error": "not found"})
	return nil
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) error {
	p := parts(r.URL.Path)
	switch {
	case len(p) == 1 && p[0] == "health":
		writeJSON(w, 200, map[string]any{"ok": true})
		return nil
	case len(p) == 1 && p[0] == "config":
		c, err := s.Svc.Cfg.Summary()
		if err != nil {
			return err
		}
		writeJSON(w, 200, c)
		return nil
	}
	if len(p) >= 2 && p[0] == "tasks" && config.IDRE.MatchString(p[1]) {
		dir := s.Svc.TaskDir(p[1])
		sub := strings.Join(p[2:], "/")
		switch {
		case len(p) == 2 && status.Exists(dir):
			st, err := status.Read(dir)
			if err != nil {
				return err
			}
			writeJSON(w, 200, st)
			return nil
		case sub == "output.tar.gz":
			// New layout: input/ (before) + work/ (after). Old tasks: work/ (before) + output/.
			src := filepath.Join(dir, "output")
			if fsx.IsDir(filepath.Join(dir, "input")) {
				src = filepath.Join(dir, "work")
			}
			if fsx.IsDir(src) {
				return sendTar(w, src, p[1]+"-output.tar.gz")
			}
		case sub == "changes" && fsx.Lexists(filepath.Join(dir, "changes.txt")):
			return sendFile(w, filepath.Join(dir, "changes.txt"), "text/plain; charset=utf-8")
		case sub == "patch" && fsx.Lexists(filepath.Join(dir, "changes.patch")):
			return sendFile(w, filepath.Join(dir, "changes.patch"), "text/x-diff; charset=utf-8")
		case sub == "artifacts.tar.gz" && fsx.IsDir(filepath.Join(dir, "artifacts")):
			return sendTar(w, filepath.Join(dir, "artifacts"), p[1]+"-artifacts.tar.gz")
		case sub == "events" && fsx.Lexists(filepath.Join(dir, "events.jsonl")):
			return sendFile(w, filepath.Join(dir, "events.jsonl"), "application/x-ndjson")
		}
	}
	writeJSON(w, 404, map[string]any{"error": "not found"})
	return nil
}

func sendFile(w http.ResponseWriter, p, ctype string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.WriteHeader(200)
	_, err = io.Copy(w, f)
	return err
}

// sendTar streams src as a tar.gz ("./" entries, symlinks as links); the connection
// closes at the end.
func sendTar(w http.ResponseWriter, src, filename string) error {
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Connection", "close")
	w.WriteHeader(200)
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		return openshell.AddTarEntry(tw, p, openshell.TarName(".", filepath.ToSlash(rel)), d)
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
