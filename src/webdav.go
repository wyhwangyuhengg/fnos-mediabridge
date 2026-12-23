package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

var writeMethods = map[string]bool{
	"PUT": true, "DELETE": true, "MKCOL": true, "MOVE": true, "COPY": true,
	"PROPPATCH": true, "LOCK": true, "UNLOCK": true,
}

// roFS wraps a webdav.FileSystem and rejects every write operation.
type roFS struct{ webdav.FileSystem }

func (f roFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	return os.ErrPermission
}
func (f roFS) RemoveAll(ctx context.Context, name string) error { return os.ErrPermission }
func (f roFS) Rename(ctx context.Context, oldName, newName string) error {
	return os.ErrPermission
}
func (f roFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, os.ErrPermission
	}
	return f.FileSystem.OpenFile(ctx, name, flag, perm)
}

type WebDAVServer struct {
	mu        sync.Mutex
	logger    *Logger
	varDir    string
	srv       *http.Server // HTTP listener
	tlsSrv    *http.Server // HTTPS listener (dual-port mode)
	current   WebDAVConfig
	tlsActive bool
	certPath  string
	keyPath   string
}

func NewWebDAVServer(logger *Logger, varDir string) *WebDAVServer {
	return &WebDAVServer{logger: logger, varDir: varDir}
}

func (w *WebDAVServer) TLSActive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tlsActive
}

func (w *WebDAVServer) CertPaths() (cert, key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.certPath, w.keyPath
}

// Reload tears down the old listener and starts a new one. A bad config never
// takes down the management service: the error is logged and returned.
func (w *WebDAVServer) Reload(c WebDAVConfig) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
	if !c.Enable {
		w.logger.Printf("WebDAV 服务未启用")
		return nil
	}
	if c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("WebDAV 端口无效: %d", c.Port)
	}
	if c.Prefix == "" {
		c.Prefix = "/dav"
	}
	if !strings.HasPrefix(c.Prefix, "/") {
		c.Prefix = "/" + c.Prefix
	}
	c.Prefix = strings.TrimRight(c.Prefix, "/")
	if _, err := os.Stat(c.Root); err != nil {
		return fmt.Errorf("媒体目录不可访问: %s (%v)", c.Root, err)
	}

	var fs webdav.FileSystem = webdav.Dir(c.Root)
	if c.ReadOnly {
		fs = roFS{fs}
	}
	h := &webdav.Handler{
		FileSystem: fs,
		LockSystem: webdav.NewMemLS(),
		Prefix:     c.Prefix,
		Logger: func(r *http.Request, err error) {
			if err != nil {
				w.logger.Printf("WebDAV: %s %s -> %v", r.Method, r.URL.Path, err)
			}
		},
	}
	var handler http.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if c.User != "" && !basicOK(r, c.User, c.Pass) {
			rw.Header().Set("WWW-Authenticate", `Basic realm="MediaBridge WebDAV"`)
			http.Error(rw, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if c.ReadOnly && writeMethods[r.Method] {
			http.Error(rw, "Read-only WebDAV: write operations are disabled", http.StatusForbidden)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(r.URL.Path, c.Prefix+"/") && strings.HasSuffix(r.URL.Path, "/") {
			serveBrowse(rw, r, c, strings.TrimPrefix(r.URL.Path, c.Prefix))
			return
		}
		h.ServeHTTP(rw, r)
	})

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", c.Port))
	if err != nil {
		return fmt.Errorf("WebDAV 端口 %d 监听失败: %w", c.Port, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	w.srv = srv
	w.current = c
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			w.logger.Printf("WebDAV 服务异常退出: %v", err)
		}
	}()
	w.logger.Printf("WebDAV 已启动: http://0.0.0.0:%d%s/  目录=%s  只读=%v  认证=%v",
		c.Port, c.Prefix, c.Root, c.ReadOnly, c.User != "")

	// Dual-port mode: serve the very same handler over TLS on a second port.
	if !c.TLSEnable {
		return nil
	}
	certPath, keyPath, err := resolveCert(c, w.varDir)
	if err != nil {
		w.logger.Printf("WebDAV HTTPS 启用失败: %v", err)
		return fmt.Errorf("WebDAV HTTPS 启用失败: %w", err)
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return fmt.Errorf("证书加载失败: %w", err)
	}
	tlsLn, err := net.Listen("tcp", fmt.Sprintf(":%d", c.TLSPort))
	if err != nil {
		return fmt.Errorf("WebDAV HTTPS 端口 %d 监听失败: %w", c.TLSPort, err)
	}
	tlsCfg := &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	tlsSrv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	w.tlsSrv = tlsSrv
	w.tlsActive = true
	w.certPath, w.keyPath = certPath, keyPath
	go func() {
		if err := tlsSrv.Serve(tls.NewListener(tlsLn, tlsCfg)); err != nil && err != http.ErrServerClosed {
			w.logger.Printf("WebDAV HTTPS 服务异常退出: %v", err)
		}
	}()
	w.logger.Printf("WebDAV HTTPS 已启动: https://0.0.0.0:%d%s/  证书=%s (%s)",
		c.TLSPort, c.Prefix, certPath, c.CertMode)
	return nil
}

func (w *WebDAVServer) stopLocked() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if w.tlsSrv != nil {
		_ = w.tlsSrv.Shutdown(ctx)
		w.tlsSrv = nil
	}
	if w.srv != nil {
		_ = w.srv.Shutdown(ctx)
		w.srv = nil
	}
	w.tlsActive = false
	w.certPath, w.keyPath = "", ""
}

func (w *WebDAVServer) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

func (w *WebDAVServer) Config() WebDAVConfig {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.current
}

func basicOK(r *http.Request, user, pass string) bool {
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(u), []byte(user)) == 1 &&
		subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
}

func serveBrowse(w http.ResponseWriter, r *http.Request, c WebDAVConfig, rel string) {
	clean := path.Clean("/" + rel)
	dir := filepath.Join(c.Root, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	// never escape the configured root
	root := filepath.Clean(c.Root)
	cleanDir := filepath.Clean(dir)
	if cleanDir != root && !strings.HasPrefix(cleanDir, root+string(os.PathSeparator)) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return entries[i].Name() < entries[j].Name()
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>MediaBridge - %s</title>
<style>body{font:14px/1.6 system-ui,sans-serif;max-width:900px;margin:32px auto;color:#222}a{color:#2563eb;text-decoration:none}li{padding:3px 0}small{color:#888}</style></head>
<body><h2>MediaBridge · %s</h2><small>只读索引 · 支持 WebDAV PROPFIND</small><ul>`, html.EscapeString(clean), html.EscapeString(clean))
	if clean != "/" {
		parent := path.Dir(strings.TrimSuffix(clean, "/"))
		if parent == "/" {
			parent = ""
		}
		fmt.Fprintf(w, `<li><a href="%s">..</a></li>`, html.EscapeString(c.Prefix+parent+"/"))
	}
	for _, e := range entries {
		name := e.Name()
		href := c.Prefix + path.Join(clean, name)
		if e.IsDir() {
			href += "/"
			name += "/"
		}
		size := ""
		if fi, err := e.Info(); err == nil && !e.IsDir() {
			size = fmt.Sprintf(" <small>%.1f MB</small>", float64(fi.Size())/1024/1024)
		}
		fmt.Fprintf(w, `<li><a href="%s">%s</a>%s</li>`, html.EscapeString(href), html.EscapeString(name), size)
	}
	fmt.Fprint(w, "</ul></body></html>")
}
