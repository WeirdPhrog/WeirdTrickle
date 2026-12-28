package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"magitrickle/api/auth"
	"magitrickle/api/utils"
	v1 "magitrickle/api/v1"
	"magitrickle/app"
	"magitrickle/constant"
	"magitrickle/models"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/rs/zerolog/log"
)

const (
	noSkinFoundPlaceholder = "<!DOCTYPE html><html><head><title>WeirdTrickle</title></head><body><h1>WeirdTrickle</h1><p>WebUI files not found.</p></body></html>"
	skinsFolderLocation    = constant.AppShareDir + "/skins"
)

var versionedAsset = regexp.MustCompile(`^/assets/[^/]+-[A-Za-z0-9_-]{8,}\.(js|css|woff2|png|svg)$`)

// SetupHTTP starts the WebUI server. Cancelling ctx also cancels the downloads
// that running requests wait for; Shutdown alone would wait for them.
func SetupHTTP(ctx context.Context, a app.Main, errChan chan error) (*http.Server, error) {
	if !a.Config().HTTPWeb.Enabled {
		log.Info().Msg("HTTP WebUI disabled by configuration")
		return nil, nil
	}

	addr := a.Config().HTTPWeb.Host.HostPort()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("error while listening HTTP %s: %v", addr, err)
	}

	srv := &http.Server{
		Handler:           newHTTPHandler(a),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	log.Info().Msgf("Starting HTTP server on %s", addr)
	go func() {
		if e := srv.Serve(listener); e != nil && e != http.ErrServerClosed {
			errChan <- fmt.Errorf("failed to serve HTTP: %v", e)
		}
		listener.Close()
	}()
	return srv, nil
}

func newHTTPHandler(a app.Main) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(browserProtection)
	r.Use(hostProtection(a))
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/api/") {
				next.ServeHTTP(w, r)
				return
			}
			if !a.Config().HTTPWeb.Auth.Enabled || r.URL.Path == "/api/v1/auth" {
				next.ServeHTTP(w, r)
				return
			}
			auth.Middleware(a)(next).ServeHTTP(w, r)
		})
	})
	r.Mount("/api/v1", v1.NewRouter(a))
	static := func(w http.ResponseWriter, r *http.Request) {
		serveSkin(skinsFolderLocation, a.Config().HTTPWeb.Skin, w, r)
	}
	r.Get("/*", static)
	r.Head("/*", static)
	return r
}

func serveSkin(base, skin string, w http.ResponseWriter, r *http.Request) {
	originalFilePath := path.Clean("/" + r.URL.Path)
	if !models.ValidSkinName(skin) || strings.ContainsAny(originalFilePath, "\\\x00") {
		skinError(w, r, http.StatusNotFound, "file not found")
		return
	}
	dir := filepath.Join(base, skin)
	name := strings.TrimPrefix(originalFilePath, "/")
	if name == "" {
		name = "index.html"
	}
	for {
		file, err := os.OpenInRoot(dir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				skinError(w, r, http.StatusNotFound, "file not found")
			} else {
				skinError(w, r, http.StatusInternalServerError, "failed to read file")
			}
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err == nil && info.IsDir() && path.Base(name) != "index.html" {
			name = path.Join(name, "index.html")
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			skinError(w, r, http.StatusNotFound, "file not found")
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		if versionedAsset.MatchString(originalFilePath) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		ext := filepath.Ext(name)
		switch strings.ToLower(ext) {
		case ".woff2":
			w.Header().Set("Content-Type", "font/woff2")
		case ".webmanifest":
			w.Header().Set("Content-Type", "application/manifest+json")
		case ".json":
			w.Header().Set("Content-Type", "application/json")
		case ".html":
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "text/html")
		case ".css":
			w.Header().Set("Content-Type", "text/css")
		case ".js":
			w.Header().Set("Content-Type", "application/javascript")
		case ".ico":
			w.Header().Set("Content-Type", "image/x-icon")
		case ".png":
			w.Header().Set("Content-Type", "image/png")
		case ".svg":
			w.Header().Set("Content-Type", "image/svg+xml")
		default:
			w.Header().Set("Content-Type", "text/plain")
		}
		http.ServeContent(w, r, info.Name(), info.ModTime(), file)
		return
	}
}

func skinError(w http.ResponseWriter, r *http.Request, code int, message string) {
	if code == http.StatusNotFound && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		if r.Method != http.MethodHead {
			w.Write([]byte(noSkinFoundPlaceholder))
		}
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(code)
		return
	}
	utils.WriteError(w, code, message)
}
