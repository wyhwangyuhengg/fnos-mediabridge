package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StrmStatus is the runtime view shown in the management UI.
type StrmStatus struct {
	Enable     bool   `json:"enable"`
	Base       string `json:"base"`
	Host       string `json:"host"`
	Port       string `json:"port"`
	Protocol   string `json:"protocol"`
	HostMode   string `json:"host_mode"`
	PortMode   string `json:"port_mode"`
	FixedPort  int    `json:"fixed_port"`
	OutputDir  string `json:"output_dir"`
	SourceDir  string `json:"source_dir"`
	TunnelID   string `json:"tunnel_id"`
	Count      int    `json:"count"`
	LastScan   string `json:"last_scan"`
	LastChange string `json:"last_change"`
	LastResult string `json:"last_result"`
	LastError  string `json:"last_error"`
	Sample     string `json:"sample"`
}

// SyncResult summarizes one incremental synchronization pass.
type SyncResult struct {
	Created int    `json:"created"`
	Updated int    `json:"updated"`
	Removed int    `json:"removed"`
	Skipped int    `json:"skipped"`
	Total   int    `json:"total"`
	Base    string `json:"base"`
}

type StrmManager struct {
	mu      sync.Mutex // serializes sync passes
	stMu    sync.RWMutex
	varDir  string
	store   *Store
	tunnels *TunnelManager
	logger  *Logger
	status  StrmStatus
	stop    chan struct{}
	done    chan struct{}
	wake    chan struct{}
}

func NewStrmManager(varDir string, store *Store, tunnels *TunnelManager, logger *Logger) *StrmManager {
	return &StrmManager{
		varDir: varDir, store: store, tunnels: tunnels, logger: logger,
		stop: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1),
	}
}

func (s *StrmManager) strmDir() string      { return filepath.Join(s.varDir, "strm") }
func (s *StrmManager) snapshotPath() string { return filepath.Join(s.strmDir(), "files.json") }

// Start launches the polling worker. It re-reads config on every tick so the
// scan interval and all STRM settings can be changed without restarting.
func (s *StrmManager) Start() {
	go func() {
		defer close(s.done)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		next := time.Time{} // scan once at startup, then every ScanInterval
		for {
			select {
			case <-s.stop:
				return
			case <-s.wake:
				cfg := s.store.Get()
				if cfg.Strm.Enable {
					s.sync(false)
					next = time.Now().Add(time.Duration(cfg.Strm.ScanInterval) * time.Second)
				}
			case <-t.C:
				cfg := s.store.Get()
				if !cfg.Strm.Enable || time.Now().Before(next) {
					continue
				}
				next = time.Now().Add(time.Duration(cfg.Strm.ScanInterval) * time.Second)
				s.sync(false)
			}
		}
	}()
}

// Wake requests an immediate incremental sync (config reload or STUN change).
func (s *StrmManager) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *StrmManager) Stop() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
}

// OnTunnelChange rewrites every .strm file so the recorded port always follows
// the current STUN mapping. Called for the tunnel selected in STRM settings.
func (s *StrmManager) OnTunnelChange(id string) {
	cfg := s.store.Get()
	if !cfg.Strm.Enable {
		return
	}
	target := cfg.Strm.TunnelID
	if target == "" && len(cfg.Tunnels) > 0 {
		target = cfg.Tunnels[0].ID
	}
	if id != target {
		return
	}
	s.logger.Printf("隧道 [%s] 映射变化，正在同步 STRM 端口", id)
	s.sync(false)
}

func (s *StrmManager) Status() StrmStatus {
	s.stMu.RLock()
	st := s.status
	s.stMu.RUnlock()
	// Before the first successful sync (e.g. waiting for a STUN mapping) the
	// runtime status is still zero-valued; surface the configured mode so the
	// UI does not misleadingly show the default.
	if st.PortMode == "" || st.HostMode == "" || st.Protocol == "" {
		cfg := s.store.Get()
		if st.PortMode == "" {
			st.PortMode = cfg.Strm.PortMode
		}
		if st.FixedPort == 0 {
			st.FixedPort = cfg.Strm.FixedPort
		}
		if st.HostMode == "" {
			st.HostMode = cfg.Strm.HostMode
		}
		if st.Protocol == "" {
			st.Protocol = cfg.Strm.Protocol
		}
	}
	return st
}

func (s *StrmManager) setError(err error) {
	s.stMu.Lock()
	defer s.stMu.Unlock()
	s.status.LastError = err.Error()
	s.status.LastScan = time.Now().Format("2006-01-02 15:04:05")
	s.status.LastResult = "未完成：" + err.Error()
	s.logger.Printf("STRM 同步失败: %v", err)
}

// Scan performs a manual sync. force=true rewrites every file and removes
// orphaned .strm files found in the output tree.
func (s *StrmManager) Scan(force bool) (SyncResult, error) {
	return s.sync(force)
}

// base builds the URL prefix for .strm files:
//
//	scheme://[user:pass@]host:port/<webdav prefix>/
//
// host comes from the STUN public address or a fixed domain; by default the
// port comes from the current STUN public mapping (so it follows the tunnel),
// but port_mode=fixed pins it (used with NAT-PMP/PCP fixed mappings).
func (s *StrmManager) base(cfg Config) (base, host, port string, err error) {
	sc := cfg.Strm
	scheme := strings.ToLower(strings.TrimSpace(sc.Protocol))
	if scheme != "https" {
		scheme = "http"
	}
	id := sc.TunnelID
	if id == "" && len(cfg.Tunnels) > 0 {
		id = cfg.Tunnels[0].ID
	}
	addr, mappedPort := s.tunnels.PublicEndpoint(id)
	port = mappedPort
	if sc.PortMode == "fixed" {
		if sc.FixedPort <= 0 || sc.FixedPort > 65535 {
			return "", "", "", fmt.Errorf("固定端口模式下需填写有效的固定端口（1-65535）")
		}
		port = strconv.Itoa(sc.FixedPort)
		if addr == "" {
			return "", "", "", fmt.Errorf("等待 STUN 公网地址（隧道 %s）；固定端口模式仍需来源隧道提供公网 IP", id)
		}
	} else if addr == "" || port == "" {
		return "", "", "", fmt.Errorf("等待 STUN 公网映射（隧道 %s）；请在「STUN 隧道」启用隧道", id)
	}
	host = addr
	if sc.HostMode == "domain" {
		host = strings.TrimSpace(sc.Domain)
		if host == "" {
			return "", "", "", fmt.Errorf("固定域名未填写")
		}
		// tolerate a pasted URL / trailing path
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		host = strings.SplitN(host, "/", 2)[0]
		host = strings.Trim(host, "[]")
	}
	prefix := strings.TrimRight(cfg.WebDAV.Prefix, "/") + "/"
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: prefix}
	if sc.EmbedAuth && cfg.WebDAV.User != "" {
		u.User = url.UserPassword(cfg.WebDAV.User, cfg.WebDAV.Pass)
	}
	return u.String(), host, port, nil
}

// strmURL appends a media relative path to the base, percent-encoding it.
func strmURL(base, rel string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base + rel
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimPrefix(path.Clean("/"+rel), "/")
	u.RawPath = "" // force EscapedPath() to re-encode non-ASCII characters
	return u.String()
}

func parseExts(spec string) map[string]bool {
	out := map[string]bool{}
	for _, e := range strings.FieldsFunc(spec, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t' || r == ';'
	}) {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			e = "." + e
		}
		out[e] = true
	}
	return out
}

// scanMedia walks the feature-1 media directory and returns slash-separated
// relative paths of files whose extension is in exts.
func scanMedia(root string, exts map[string]bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "@eaDir") {
				return filepath.SkipDir
			}
			return nil
		}
		if !exts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func (s *StrmManager) loadSnapshot() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(s.snapshotPath())
	if err != nil {
		return out
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return map[string]string{}
	}
	return out
}

func (s *StrmManager) saveSnapshot(m map[string]string) error {
	if err := os.MkdirAll(s.strmDir(), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.snapshotPath(), b, 0644)
}

func looksLikeStrm(b []byte) bool {
	t := strings.TrimSpace(string(b))
	return strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://")
}

// cleanupOrphans removes .strm files in the output tree that are not in wanted.
func cleanupOrphans(out string, wanted map[string]string) (int, error) {
	keep := map[string]bool{}
	for _, v := range wanted {
		keep[filepath.ToSlash(v)] = true
	}
	var stale []string
	_ = filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.EqualFold(filepath.Ext(d.Name()), ".strm") {
			return nil
		}
		rel, e := filepath.Rel(out, p)
		if e != nil {
			return nil
		}
		if !keep[filepath.ToSlash(rel)] {
			stale = append(stale, p)
		}
		return nil
	})
	n := 0
	for _, p := range stale {
		if b, err := os.ReadFile(p); err == nil && looksLikeStrm(b) {
			if err := os.Remove(p); err == nil {
				n++
			}
		}
	}
	return n, nil
}

// sync is the single incremental generation pass. A file is only rewritten
// when its content changes, so a port change rewrites every file while an
// unchanged pass does not touch mtimes (avoiding media-library rescans).
func (s *StrmManager) sync(force bool) (SyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := SyncResult{}
	cfg := s.store.Get()
	sc := cfg.Strm
	if !sc.Enable {
		s.stMu.Lock()
		s.status.Enable = false
		s.status.LastResult = "未启用"
		s.stMu.Unlock()
		return res, nil
	}
	base, host, port, err := s.base(cfg)
	if err != nil {
		s.setError(err)
		return res, err
	}
	res.Base = base
	src := sc.SourceDir
	if src == "" {
		src = cfg.WebDAV.Root // feature 1 is the ONLY source
	}
	out := sc.OutputDir
	if err := os.MkdirAll(out, 0755); err != nil {
		s.setError(fmt.Errorf("输出目录不可写: %w", err))
		return res, err
	}
	media, err := scanMedia(src, parseExts(sc.Exts))
	if err != nil {
		s.setError(fmt.Errorf("媒体目录扫描失败: %w", err))
		return res, err
	}
	snap := s.loadSnapshot()
	wanted := make(map[string]string, len(media))
	prevBase := s.Status().Base

	for _, rel := range media {
		strmRel := strings.TrimSuffix(rel, path.Ext(rel)) + ".strm"
		wanted[rel] = strmRel
		full := filepath.Join(out, filepath.FromSlash(strmRel))
		content := strmURL(base, rel) + "\n"
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			s.setError(err)
			return res, err
		}
		old, readErr := os.ReadFile(full)
		if !force && readErr == nil && string(old) == content {
			res.Skipped++
			continue
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			s.setError(err)
			return res, err
		}
		if readErr != nil {
			res.Created++
		} else {
			res.Updated++
		}
	}
	// media files that disappeared: remove their generated .strm
	for rel, strmRel := range snap {
		if _, ok := wanted[rel]; ok {
			continue
		}
		full := filepath.Join(out, filepath.FromSlash(strmRel))
		if b, err := os.ReadFile(full); err == nil && looksLikeStrm(b) {
			if err := os.Remove(full); err == nil {
				res.Removed++
			}
		}
	}
	if force {
		n, _ := cleanupOrphans(out, wanted)
		res.Removed += n
	}
	if err := s.saveSnapshot(wanted); err != nil {
		s.setError(err)
		return res, err
	}
	res.Total = len(wanted)
	sample := strmURL(base, "示例/电影.mkv")
	if len(media) > 0 {
		sample = strmURL(base, media[0])
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	changed := res.Created+res.Updated+res.Removed > 0
	s.stMu.Lock()
	s.status = StrmStatus{
		Enable: true, Base: base, Host: host, Port: port,
		Protocol: strings.ToLower(sc.Protocol), HostMode: sc.HostMode,
		PortMode: sc.PortMode, FixedPort: sc.FixedPort,
		OutputDir: out, SourceDir: src, TunnelID: sc.TunnelID,
		Count: len(wanted), LastScan: now,
		LastChange: s.status.LastChange, LastResult: fmt.Sprintf(
			"新增 %d / 更新 %d / 删除 %d / 未变 %d", res.Created, res.Updated, res.Removed, res.Skipped),
		LastError: "", Sample: sample,
	}
	if changed {
		s.status.LastChange = now
	}
	s.stMu.Unlock()

	if prevBase != "" && prevBase != base {
		s.logger.Printf("STRM 访问基址已随 STUN 更新: %s -> %s", prevBase, base)
	}
	if changed || force {
		s.logger.Printf("STRM 同步完成: 新增 %d 更新 %d 删除 %d 共 %d，基址 %s",
			res.Created, res.Updated, res.Removed, res.Total, base)
	}
	return res, nil
}
