package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed ui
var uiFS embed.FS

type App struct {
	store     *Store
	logger    *Logger
	dav       *WebDAVServer
	tunnels   *TunnelManager
	strm      *StrmManager
	portmap   *PortMapper
	varDir    string
	appDest   string
	startTime time.Time
}

func NewApp(store *Store, logger *Logger, dav *WebDAVServer, tunnels *TunnelManager, strm *StrmManager, portmap *PortMapper, varDir, appDest string) *App {
	return &App{store: store, logger: logger, dav: dav, tunnels: tunnels, strm: strm, portmap: portmap,
		varDir: varDir, appDest: appDest, startTime: time.Now()}
}

func (a *App) apply(cfg Config) {
	if err := a.dav.Reload(cfg.WebDAV); err != nil {
		a.logger.Printf("WebDAV 重载失败: %v", err)
	}
	// Gateway mappings must exist before natmap binds its punching port.
	before := a.portmap.Ports()
	a.portmap.Reconcile(cfg)
	after := a.portmap.Ports()
	if samePorts(before, after) {
		a.tunnels.Reload(cfg)
	} else {
		// A different (randomly assigned) external port means the old STUN
		// connection still uses the previous SNAT port — force a re-dial.
		a.logger.Printf("网关映射端口发生变化，重启隧道以重新打洞")
		a.tunnels.ReloadWithRestart(cfg)
	}
	a.strm.Wake()
}

func (a *App) state() map[string]interface{} {
	cfg := a.store.Get()
	states := a.tunnels.States()
	// merge desired tunnel list with runtime states so disabled tunnels are visible
	all := make([]map[string]interface{}, 0, len(cfg.Tunnels))
	byID := map[string]TunnelState{}
	for _, s := range states {
		byID[s.ID] = s
	}
	for _, t := range cfg.Tunnels {
		st, ok := byID[t.ID]
		item := map[string]interface{}{
			"id": t.ID, "name": t.Name, "enable": t.Enable,
			"running": false, "pid": 0, "public_addr": "", "public_port": "",
			"ip4p": "", "protocol": "", "private_port": "", "private_addr": "",
			"updated_at": "", "last_error": "", "args": "", "restart_count": 0,
			"last_script_time": "", "punch_port": t.PunchPort, "portmap_external": t.PortMapExternal,
			"portmap_ok": false, "portmap_error": "", "portmap_verified": false, "portmap_verify_note": "",
		}
		if ok {
			item["running"] = st.Running
			item["pid"] = st.Pid
			item["public_addr"] = st.PublicAddr
			item["public_port"] = st.PublicPort
			item["ip4p"] = st.IP4P
			item["protocol"] = st.Protocol
			item["private_port"] = st.PrivatePort
			item["private_addr"] = st.PrivateAddr
			item["updated_at"] = st.UpdatedAt
			item["last_error"] = st.LastError
			item["args"] = st.Args
			item["restart_count"] = st.RestartCount
			item["last_script_time"] = st.LastScriptTime
			item["punch_port"] = st.PunchPort
			item["portmap_external"] = st.PortMapExternal
			item["portmap_ok"] = st.PortMapOK
			item["portmap_error"] = st.PortMapError
		}
		// The lease is the authoritative source for the actually assigned
		// (random) gateway port and whether the gateway confirmed the rule.
		if t.PortMapEnable {
			if l, found := a.portmap.Lease(t.ID); found {
				item["portmap_external"] = l.ExternalPort
				item["portmap_ok"] = l.OK
				item["portmap_error"] = l.Error
				item["portmap_verified"] = l.Verified
				item["portmap_verify_note"] = l.VerifyNote
			}
		}
		all = append(all, item)
	}
	davCfg := a.dav.Config()
	cert, key := a.dav.CertPaths()
	return map[string]interface{}{
		"version":  appVersion,
		"uptime":   int(time.Since(a.startTime).Seconds()),
		"var_dir":  a.varDir,
		"app_dest": a.appDest,
		"config":   cfg,
		"webdav":   davCfg,
		"webdav_tls": map[string]interface{}{
			"active":    a.dav.TLSActive(),
			"port":      cfg.WebDAV.TLSPort,
			"cert_mode": cfg.WebDAV.CertMode,
			"cert":      cert,
			"key":       key,
		},
		"tunnels":     all,
		"logs":        a.logger.Tail(200),
		"strm":        a.strm.Status(),
		"portmap":     a.portmap.Status(cfg),
		"quick":       a.quickStatus(cfg),
		"natmap_path": filepath.Join(a.appDest, "bin", "natmap"),
	}
}

func samePorts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}
func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	ui, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(ui))

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		writeJSON(w, a.state())
	})
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, a.store.Get())
		case http.MethodPost:
			var cfg Config
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&cfg); err != nil {
				writeErr(w, 400, fmt.Errorf("配置解析失败: %w", err))
				return
			}
			if err := validateConfig(&cfg); err != nil {
				writeErr(w, 400, err)
				return
			}
			if err := a.store.Save(cfg); err != nil {
				writeErr(w, 500, err)
				return
			}
			a.logger.Printf("配置已保存，正在热重载服务")
			a.apply(cfg)
			writeJSON(w, map[string]interface{}{"ok": true, "state": a.state()})
		default:
			writeErr(w, 405, fmt.Errorf("method not allowed"))
		}
	})
	mux.HandleFunc("/api/reload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		cfg := a.store.Get()
		a.apply(cfg)
		a.logger.Printf("手动重载完成")
		writeJSON(w, map[string]interface{}{"ok": true, "state": a.state()})
	})
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			n, _ := strconv.Atoi(r.URL.Query().Get("lines"))
			if n <= 0 {
				n = 200
			}
			writeJSON(w, map[string]interface{}{"lines": a.logger.Tail(n)})
		case http.MethodDelete:
			a.logger.Clear()
			a.logger.Printf("日志已清空")
			writeJSON(w, map[string]bool{"ok": true})
		default:
			writeErr(w, 405, fmt.Errorf("method not allowed"))
		}
	})
	mux.HandleFunc("/api/tunnels/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/tunnels/"), "/")
		if len(parts) < 2 {
			writeErr(w, 404, fmt.Errorf("not found"))
			return
		}
		id, action := parts[0], parts[1]
		switch action {
		case "test":
			if r.Method != http.MethodPost {
				writeErr(w, 405, fmt.Errorf("method not allowed"))
				return
			}
			var body struct {
				Args []string `json:"args"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Args) == 0 {
				st := a.tunnels.stateFor(id)
				body.Args = []string{st.PublicAddr, st.PublicPort, st.IP4P, st.PrivatePort, st.Protocol, st.PrivateAddr}
			}
			out, err := a.tunnels.RunScript(id, body.Args)
			a.logger.Printf("隧道 [%s] 测试脚本: %v", id, err)
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			}
			writeJSON(w, map[string]interface{}{"ok": err == nil, "output": out, "error": errMsg})
		case "script":
			if r.Method != http.MethodPost {
				writeErr(w, 405, fmt.Errorf("method not allowed"))
				return
			}
			var body struct {
				Script string `json:"script"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
				writeErr(w, 400, err)
				return
			}
			cfg := a.store.Get()
			found := false
			for i := range cfg.Tunnels {
				if cfg.Tunnels[i].ID == id {
					cfg.Tunnels[i].Script = body.Script
					found = true
				}
			}
			if !found {
				writeErr(w, 404, fmt.Errorf("隧道不存在"))
				return
			}
			if err := a.store.Save(cfg); err != nil {
				writeErr(w, 500, err)
				return
			}
			if err := a.tunnels.RefreshScript(id, body.Script); err != nil {
				a.logger.Printf("脚本写入失败: %v", err)
				writeErr(w, 500, err)
				return
			}
			a.logger.Printf("隧道 [%s] 触发脚本已更新（不中断隧道）", id)
			writeJSON(w, map[string]bool{"ok": true})
		default:
			writeErr(w, 404, fmt.Errorf("not found"))
		}
	})
	mux.HandleFunc("/api/strm/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		writeJSON(w, a.strm.Status())
	})
	mux.HandleFunc("/api/strm/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		var body struct {
			Force bool `json:"force"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		res, err := a.strm.Scan(body.Force)
		if err != nil {
			writeErr(w, 409, err)
			return
		}
		a.logger.Printf("手动 STRM 扫描完成 (force=%v): 新增 %d 更新 %d 删除 %d",
			body.Force, res.Created, res.Updated, res.Removed)
		writeJSON(w, map[string]interface{}{"ok": true, "result": res, "status": a.strm.Status()})
	})
	mux.HandleFunc("/api/strm/rebuild", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		res, err := a.strm.Scan(true)
		if err != nil {
			writeErr(w, 409, err)
			return
		}
		a.logger.Printf("STRM 强制重建完成: 新增 %d 更新 %d 删除 %d", res.Created, res.Updated, res.Removed)
		writeJSON(w, map[string]interface{}{"ok": true, "result": res, "status": a.strm.Status()})
	})
	mux.HandleFunc("/api/strm/preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		cfg := a.store.Get()
		base, _, _, err := a.strm.base(cfg)
		if err != nil {
			writeJSON(w, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]interface{}{"ok": true, "base": base, "sample": strmURL(base, "电影/示例.mkv")})
	})
	mux.HandleFunc("/api/certs/selfsigned", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		writeJSON(w, map[string]interface{}{
			"path": filepath.Join(a.varDir, "certs", "selfsigned.crt"),
			"pem":  selfSignedCertPEM(a.varDir),
		})
	})
	mux.HandleFunc("/api/portmap/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		writeJSON(w, a.portmap.Status(a.store.Get()))
	})
	mux.HandleFunc("/api/portmap/gateway", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		writeJSON(w, gatewaySnapshot(gatewayAddr(a.store.Get()), true))
	})
	mux.HandleFunc("/api/portmap/renew", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, 405, fmt.Errorf("method not allowed"))
			return
		}
		cfg := a.store.Get()
		status := a.portmap.Renew(cfg)
		a.tunnels.ReloadWithRestart(cfg)
		a.logger.Printf("已重新申请全部端口映射并重启隧道重新打洞")
		writeJSON(w, status)
	})
	// One-click public access for non-technical users: the server owns the
	// config mutation so a stale UI snapshot can never overwrite it.
	mux.HandleFunc("/api/quick", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, a.quickStatus(a.store.Get()))
		case http.MethodPost:
			var body struct {
				Enable *bool `json:"enable"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
			on := true
			if body.Enable != nil {
				on = *body.Enable
			}
			cfg := a.store.Get()
			quickToggle(&cfg, on)
			if err := validateConfig(&cfg); err != nil {
				writeErr(w, 400, err)
				return
			}
			if err := a.store.Save(cfg); err != nil {
				writeErr(w, 500, err)
				return
			}
			if on {
				a.logger.Printf("一键公网直连：已开启端口映射与 STUN 隧道")
			} else {
				a.logger.Printf("一键公网直连：已关闭")
			}
			a.apply(cfg)
			writeJSON(w, map[string]interface{}{"ok": true, "state": a.state(), "quick": a.quickStatus(cfg)})
		default:
			writeErr(w, 405, fmt.Errorf("method not allowed"))
		}
	})
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"ok": true, "version": appVersion})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, 404, fmt.Errorf("not found"))
			return
		}
		fileServer.ServeHTTP(w, r)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := a.store.Get()
		if cfg.ManageUser != "" && !basicOK(r, cfg.ManageUser, cfg.ManagePass) {
			w.Header().Set("WWW-Authenticate", `Basic realm="MediaBridge"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func validateConfig(c *Config) error {
	normalizeConfig(c)
	if c.ManagePort <= 0 || c.ManagePort > 65535 {
		return fmt.Errorf("管理端口无效")
	}
	if c.WebDAV.Port <= 0 || c.WebDAV.Port > 65535 {
		return fmt.Errorf("WebDAV 端口无效")
	}
	if c.WebDAV.Enable && c.WebDAV.Root == "" {
		return fmt.Errorf("媒体目录不能为空")
	}
	if c.ManagePort == c.WebDAV.Port {
		return fmt.Errorf("管理端口与 WebDAV 端口不能相同")
	}
	if c.WebDAV.TLSEnable {
		p := c.WebDAV.TLSPort
		if p <= 0 || p > 65535 {
			return fmt.Errorf("WebDAV HTTPS 端口无效")
		}
		if p == c.ManagePort || p == c.WebDAV.Port {
			return fmt.Errorf("WebDAV HTTPS 端口不能与管理端口/HTTP 端口相同")
		}
		if c.WebDAV.CertMode == "custom" &&
			(strings.TrimSpace(c.WebDAV.CertFile) == "" || strings.TrimSpace(c.WebDAV.KeyFile) == "") {
			return fmt.Errorf("自定义证书模式需填写证书文件与密钥文件路径")
		}
	}
	if c.Strm.Enable {
		if c.Strm.OutputDir == "" {
			return fmt.Errorf("启用 STRM 时必须填写输出目录")
		}
		if c.Strm.HostMode == "domain" && strings.TrimSpace(c.Strm.Domain) == "" {
			return fmt.Errorf("主机选择固定域名时必须填写域名")
		}
		if c.Strm.PortMode == "fixed" && (c.Strm.FixedPort <= 0 || c.Strm.FixedPort > 65535) {
			return fmt.Errorf("端口选择固定模式时必须填写有效的固定端口（1-65535）")
		}
		if c.Strm.ScanInterval < 5 {
			c.Strm.ScanInterval = 5
		}
		// STRM source is restricted to the directory exposed by feature 1.
		if c.Strm.SourceDir != "" {
			root := filepath.Clean(c.WebDAV.Root)
			src := filepath.Clean(c.Strm.SourceDir)
			if src != root && !strings.HasPrefix(src, root+string(os.PathSeparator)) {
				return fmt.Errorf("STRM 来源目录必须位于功能1的媒体目录内")
			}
		}
	}
	if c.PortMap.Mode != "" && c.PortMap.Mode != "auto" && c.PortMap.Mode != "natpmp" && c.PortMap.Mode != "pcp" {
		return fmt.Errorf("端口映射协议只能是 auto / natpmp / pcp")
	}
	seen := map[string]bool{}
	punchSeen := map[int]bool{}
	for i := range c.Tunnels {
		t := &c.Tunnels[i]
		if t.ID == "" {
			t.ID = fmt.Sprintf("tunnel-%d", time.Now().UnixNano())
		}
		if seen[t.ID] {
			return fmt.Errorf("隧道 ID 重复: %s", t.ID)
		}
		seen[t.ID] = true
		if t.Name == "" {
			t.Name = t.ID
		}
		if t.Proto == "" {
			t.Proto = "tcp"
		}
		if t.Enable {
			if t.StunServer == "" {
				return fmt.Errorf("隧道 [%s] 缺少 STUN 服务器", t.Name)
			}
			if t.BindPort == "" {
				return fmt.Errorf("隧道 [%s] 缺少绑定端口", t.Name)
			}
			if t.Forward && t.ForwardTarget == "custom" &&
				(t.ForwardPort < 0 || t.ForwardPort > 65535) {
				return fmt.Errorf("隧道 [%s] 自定义转发端口无效", t.Name)
			}
			if t.PunchPort > 65535 || t.PunchPort < 0 {
				return fmt.Errorf("隧道 [%s] 独立打洞端口无效", t.Name)
			}
			if t.PunchPort > 0 {
				if t.PunchPort == c.ManagePort || t.PunchPort == c.WebDAV.Port ||
					(c.WebDAV.TLSEnable && t.PunchPort == c.WebDAV.TLSPort) {
					return fmt.Errorf("隧道 [%s] 独立打洞端口 %d 与管理端口/WebDAV 端口冲突", t.Name, t.PunchPort)
				}
				if punchSeen[t.PunchPort] {
					return fmt.Errorf("独立打洞端口 %d 被多条隧道重复使用", t.PunchPort)
				}
				punchSeen[t.PunchPort] = true
			}
			if t.PortMapEnable {
				if !c.PortMap.Enable {
					return fmt.Errorf("隧道 [%s] 申请了端口映射，但「端口映射」总开关未启用", t.Name)
				}
				if t.PortMapExternal < 0 || t.PortMapExternal > 65535 {
					return fmt.Errorf("隧道 [%s] 建议的网关外部端口无效", t.Name)
				}
				if pp := effectivePunchPort(*t, *c); t.PortMapExternal > 0 && t.PortMapExternal == pp {
					return fmt.Errorf("隧道 [%s] 的网关外部端口不能与独立打洞端口 %d 相同（双层 NAT 下 SNAT 不稳定），请换一个或填 0 由应用自动分配", t.Name, pp)
				}
			}
		}
	}
	return nil
}

/* ---------- One-click public access (1.4.0) ---------- */

// quickToggle flips all the switches needed for public access in one shot.
// Defaults are already on for a fresh install; this is mainly for users who
// turned it off, and for the "关闭公网直连" button on the overview page.
func quickToggle(c *Config, on bool) {
	if len(c.Tunnels) == 0 {
		d := defaultConfig()
		c.Tunnels = d.Tunnels
	}
	c.PortMap.Enable = on
	if !on {
		c.Tunnels[0].Enable = false
		c.Tunnels[0].PortMapEnable = false
		return
	}
	c.PortMap.Mode = "auto"
	if c.PortMap.Lifetime < 60 {
		c.PortMap.Lifetime = 600
	}
	t := &c.Tunnels[0]
	t.Enable = true
	t.PortMapEnable = true
	// Let the gateway pick a free external port; never reuse a stale one.
	t.PortMapExternal = 0
	if t.ForwardTarget == "" {
		t.ForwardTarget = "webdav"
	}
	if t.StunServer == "" {
		t.StunServer = "turn.cloudflare.com"
	}
	if !strings.EqualFold(t.Proto, "udp") && t.HTTPServer == "" {
		t.HTTPServer = "qq.com"
	}
	if t.BindPort == "" {
		t.BindPort = strconv.Itoa(c.WebDAV.Port)
	}
	if t.KeepAlive <= 0 {
		t.KeepAlive = 60
	}
}

// quickStatus is the single small payload the overview page needs: the public
// URL to test, whether it is ready, and a plain-language reason if not.
func (a *App) quickStatus(cfg Config) map[string]interface{} {
	states := map[string]TunnelState{}
	for _, s := range a.tunnels.States() {
		states[s.ID] = s
	}
	var chosen Tunnel
	var st TunnelState
	for _, t := range cfg.Tunnels {
		if t.Enable {
			chosen, st = t, states[t.ID]
			break
		}
	}
	prefix := cfg.WebDAV.Prefix
	if prefix == "" {
		prefix = "/dav"
	}
	scheme := "http"
	if cfg.WebDAV.TLSEnable && chosen.ForwardTarget == "webdav_tls" {
		scheme = "https"
	}
	lanURL := fmt.Sprintf("%s://<NAS-IP>:%d%s/", scheme, cfg.WebDAV.Port, prefix)
	publicURL := ""
	if st.PublicAddr != "" && st.PublicPort != "" {
		publicURL = fmt.Sprintf("%s://%s:%s%s/", scheme, st.PublicAddr, st.PublicPort, prefix)
	}
	enable := cfg.PortMap.Enable && chosen.Enable
	verified := true
	if chosen.PortMapEnable {
		l, ok := a.portmap.Lease(chosen.ID)
		verified = ok && l.OK && l.Verified
	}
	ready := enable && st.Running && publicURL != "" && verified
	reason := ""
	switch {
	case !enable:
		reason = "公网直连已关闭，点击下方按钮一键开启"
	case !st.Running:
		reason = "正在建立 STUN 隧道，请稍候…（需 NAT1 / 全锥型网络）"
	case publicURL == "":
		reason = "等待 STUN 返回公网 IP 与端口…"
	case !verified:
		reason = "网关映射尚未确认，可到「端口映射」页查看回查结果"
	default:
		reason = "公网地址已可用；端口会随运营商映射变化而变化，请以此处显示为准"
	}
	return map[string]interface{}{
		"enable": enable, "ready": ready, "reason": reason,
		"public_url": publicURL, "lan_url": lanURL,
		"public_addr": st.PublicAddr, "public_port": st.PublicPort,
		"punch_port": chosen.PunchPort, "portmap_verified": verified,
		"gateway": gatewayAddr(cfg),
	}
}
