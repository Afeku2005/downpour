package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed web/index.html
var page string

//go:embed extension
var extensionFiles embed.FS

// newServer keeps other websites out: they could otherwise reach this address
// from the user's browser. The window proves itself with a token, the add-on
// with its Origin, which a web page can't fake.
func newServer(m *Manager, addr string, quit func()) http.Handler {
	b := make([]byte, 24)
	rand.Read(b)
	token := hex.EncodeToString(b)
	html := []byte(strings.Replace(page, "__TOKEN__", token, 1))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("downpour")) })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(html)
	})

	api := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(token)) != 1 {
				reply(w, 403, map[string]string{"error": "Reload this window"})
				return
			}
			answer(w, r, fn)
		})
	}
	addon := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			o := r.Header.Get("Origin")
			if !strings.HasPrefix(o, "chrome-extension://") && !strings.HasPrefix(o, "moz-extension://") {
				reply(w, 403, map[string]string{"error": "Not allowed"})
				return
			}
			answer(w, r, fn)
		})
	}

	api("GET /api/state", func(r *http.Request) (any, error) { return m.View(), nil })
	api("POST /api/add", func(r *http.Request) (any, error) {
		var in struct {
			Links []string `json:"links"`
			AddRequest
		}
		if err := read(r, &in); err != nil {
			return nil, err
		}
		if len(in.Links) != 1 {
			in.Name = "" // one name can't fit several files
		}
		added, failed := 0, []string{}
		for _, l := range in.Links {
			q := in.AddRequest
			q.URL = l
			if _, err := m.Add(q); err != nil {
				failed = append(failed, err.Error())
			} else {
				added++
			}
		}
		if added == 0 && len(failed) > 0 {
			return nil, errors.New(failed[0])
		}
		return map[string]any{"added": added, "failed": failed}, nil
	})
	api("POST /api/do", func(r *http.Request) (any, error) {
		var in struct{ ID, Action, URL string }
		if err := read(r, &in); err != nil {
			return nil, err
		}
		if in.Action == "open" || in.Action == "folder" {
			p, err := m.FilePath(in.ID)
			if err != nil {
				return nil, err
			}
			if in.Action == "open" {
				return nil, openPath(p)
			}
			return nil, showInFolder(p)
		}
		return nil, m.Do(in.ID, in.Action, in.URL)
	})
	api("POST /api/all", func(r *http.Request) (any, error) {
		var in struct{ Action string }
		if err := read(r, &in); err != nil {
			return nil, err
		}
		m.DoAll(in.Action)
		return nil, nil
	})
	api("POST /api/settings", func(r *http.Request) (any, error) {
		var s Settings
		if err := read(r, &s); err != nil {
			return nil, err
		}
		return nil, m.SetSettings(s)
	})
	api("POST /api/addon", func(r *http.Request) (any, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir := filepath.Join(home, "Downpour Browser Add-on")
		return map[string]string{"folder": dir}, writeExtension(dir)
	})
	api("POST /api/quit", func(r *http.Request) (any, error) { quit(); return nil, nil })

	addon("POST /ext/ping", func(r *http.Request) (any, error) { return map[string]bool{"ok": true}, nil })
	addon("POST /ext/add", func(r *http.Request) (any, error) {
		var in AddRequest
		if err := read(r, &in); err != nil {
			return nil, err
		}
		in.Dir = "" // only the window chooses folders
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		id, err := m.AddChecked(ctx, in)
		return map[string]string{"id": id}, err
	})

	port := addr[strings.LastIndex(addr, ":"):]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A hostile site can point its own name at 127.0.0.1; refuse those.
		if r.Host != "127.0.0.1"+port && r.Host != "localhost"+port {
			http.Error(w, "Not allowed", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func read(r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v); err != nil {
		return errors.New("Couldn't read that request")
	}
	return nil
}

func answer(w http.ResponseWriter, r *http.Request, fn func(*http.Request) (any, error)) {
	v, err := fn(r)
	if err != nil {
		reply(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if v == nil {
		v = map[string]bool{"ok": true}
	}
	reply(w, 200, v)
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeExtension(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return fs.WalkDir(extensionFiles, "extension", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := extensionFiles.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, filepath.Base(p)), b, 0o644)
	})
}
