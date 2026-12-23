package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const appVersion = "1.4.0"

type WebDAVConfig struct {
	Enable     bool   `json:"enable"`
	Port       int    `json:"port"`
	Root       string `json:"root"`
	Prefix     string `json:"prefix"`
	User       string `json:"user"`
	Pass       string `json:"pass"`
	ReadOnly   bool   `json:"read_only"`
	TLSEnable  bool   `json:"tls_enable"`  // serve HTTPS in addition to HTTP
	TLSPort    int    `json:"tls_port"`    // HTTPS port (dual-port mode)
	CertMode   string `json:"cert_mode"`   // selfsigned | custom
	CertFile   string `json:"cert_file"`   // custom: cert PEM path
	KeyFile    string `json:"key_file"`    // custom: key PEM path
	TLSDomains string `json:"tls_domains"` // selfsigned: extra SAN names/IPs
}

type Tunnel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Enable        bool   `json:"enable"`
	Proto         string `json:"proto"`       // tcp | udp
	StunServer    string `json:"stun_server"` // -s
	HTTPServer    string `json:"http_server"` // -h (TCP keep-alive)
	BindPort      string `json:"bind_port"`   // -b, e.g. "16602" or "20000-20010"
	KeepAlive     int    `json:"keep_alive"`  // -k
	CheckCycle    int    `json:"check_cycle"` // -c (UDP)
	Interface     string `json:"interface"`   // -i
	Forward       bool   `json:"forward"`
	ForwardTarget string `json:"forward_target"` // webdav | public | custom
	ForwardIP     string `json:"forward_ip"`     // -t
	ForwardPort   int    `json:"forward_port"`   // -p (custom target; 0 = use public port)
	// 1.3.0: a dedicated punching port decouples natmap from the WebDAV
	// listener, and an optional NAT-PMP/PCP lease fixes the middle-NAT hop.
	PunchPort       int    `json:"punch_port"`       // 0 = derive from bind_port
	PortMapEnable   bool   `json:"portmap_enable"`   // opt in to gateway mapping
	PortMapExternal int    `json:"portmap_external"` // suggested gateway external port, 0 = auto
	ExtraArgs       string `json:"extra_args"`
	Script          string `json:"script"`
	Note            string `json:"note"`
}

// StrmConfig controls .strm generation. The ONLY source is the media directory
// exposed by feature 1 (WebDAV); no cloud-drive/remote scanning is involved.
type StrmConfig struct {
	Enable       bool   `json:"enable"`
	OutputDir    string `json:"output_dir"`    // where the .strm mirror tree is written
	SourceDir    string `json:"source_dir"`    // empty = WebDAV.Root; may be a subdir of it
	Exts         string `json:"exts"`          // comma separated media extensions
	HostMode     string `json:"host_mode"`     // stun | domain
	Domain       string `json:"domain"`        // fixed domain/host when host_mode=domain
	Protocol     string `json:"protocol"`      // http | https
	TunnelID     string `json:"tunnel_id"`     // which tunnel supplies the public address
	PortMode     string `json:"port_mode"`     // stun (follow mapping) | fixed
	FixedPort    int    `json:"fixed_port"`    // used when port_mode=fixed
	EmbedAuth    bool   `json:"embed_auth"`    // embed WebDAV Basic credentials in URL
	ScanInterval int    `json:"scan_interval"` // seconds between directory polls
}

type Config struct {
	Version    int           `json:"version"`
	ManagePort int           `json:"manage_port"`
	ManageUser string        `json:"manage_user"`
	ManagePass string        `json:"manage_pass"`
	WebDAV     WebDAVConfig  `json:"webdav"`
	Tunnels    []Tunnel      `json:"tunnels"`
	Strm       StrmConfig    `json:"strm"`
	PortMap    PortMapConfig `json:"portmap"`
}

func defaultConfig() Config {
	return Config{
		Version:    4,
		ManagePort: 16601,
		WebDAV: WebDAVConfig{
			Enable:   true,
			Port:     16602,
			Root:     "/vol1/1000/Media",
			Prefix:   "/dav",
			ReadOnly: true,
			CertMode: "selfsigned",
		},
		// 1.4.0: a fresh install is公网直连-ready out of the box — no need to
		// hunt through three pages to turn on the tunnel and gateway mapping.
		Tunnels: []Tunnel{{
			ID:            "tunnel-1",
			Name:          "WebDAV 直连",
			Enable:        true,
			Proto:         "tcp",
			StunServer:    "turn.cloudflare.com",
			HTTPServer:    "qq.com",
			BindPort:      "16602",
			KeepAlive:     60,
			ForwardTarget: "webdav",
			PortMapEnable: true,
			Script:        defaultNotifyScript,
		}},
		Strm: StrmConfig{
			Enable:       false,
			Exts:         defaultMediaExts,
			HostMode:     "stun",
			Protocol:     "http",
			TunnelID:     "tunnel-1",
			PortMode:     "stun",
			ScanInterval: 30,
		},
		// Gateway is auto-detected from /proc/net/route; mode=auto tries
		// NAT-PMP then PCP. Lifetime stays hidden in simple mode.
		PortMap: PortMapConfig{Enable: true, Mode: "auto", Lifetime: 600},
	}
}

// effectivePunchPort resolves the local port natmap binds for hole punching.
// 0/missing means "use bind_port" (pre-1.3 behaviour, port reuse with WebDAV).
func effectivePunchPort(t Tunnel, cfg Config) int {
	if t.PunchPort > 0 {
		return t.PunchPort
	}
	s := strings.TrimSpace(t.BindPort)
	if i := strings.IndexByte(s, '-'); i > 0 {
		s = s[:i]
	}
	if n, err := strconv.Atoi(s); err == nil && n > 0 {
		return n
	}
	return cfg.WebDAV.Port
}

// Only files exposed by feature 1 (the WebDAV media directory) are considered.
const defaultMediaExts = ".mkv,.mp4,.avi,.mov,.m4v,.ts,.m2ts,.iso,.rmvb,.wmv,.flv,.webm,.mpg,.mpeg,.3gp,.vob,.mts,.divx"

const defaultNotifyScript = `#!/bin/sh
# MediaBridge 触发脚本示例
# natmap 会在公网映射地址建立/变化时调用本脚本，参数含义见下方说明。
# 可用环境变量：MEDIABRIDGE_PUBLIC_ADDR / _PUBLIC_PORT / _IP4P /
#               _PRIVATE_PORT / _PROTOCOL / _PRIVATE_ADDR / _WEBDAV_PORT / _WEBDAV_URL
PUBLIC_ADDR="$1"
PUBLIC_PORT="$2"
IP4P="$3"
PRIVATE_PORT="$4"
PROTOCOL="$5"
PRIVATE_ADDR="$6"

echo "[$(date '+%F %T')] 映射更新: ${PROTOCOL} ${PUBLIC_ADDR}:${PUBLIC_PORT} -> ${PRIVATE_ADDR}:${PRIVATE_PORT}" >> "${MEDIABRIDGE_VAR}/logs/notify.log"

# 示例：把公网访问地址推送到企业微信机器人（按需取消注释并替换 KEY）
# curl -sS -X POST "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=YOUR_KEY" \
#   -H 'Content-Type: application/json' \
#   -d "{\"msgtype\":\"text\",\"text\":{\"content\":\"WebDAV: http://${PUBLIC_ADDR}:${PUBLIC_PORT}/dav/\"}}"
`

// wizardEnv reads a wizard field, tolerating both the plain field name and
// the wizard_ prefixed form used by some fnOS versions / ui config templates.
func wizardEnv(name string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		v = strings.TrimSpace(os.Getenv("wizard_" + name))
	}
	return v
}

func envInt(name string, def int) int {
	v := wizardEnv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envStr(name string, def string) string {
	v := wizardEnv(name)
	if v == "" {
		return def
	}
	return v
}

// applyWizardEnv overlays wizard fields (wizard `field` names become env vars) onto the config.
func applyWizardEnv(c *Config) {
	// wizard/install and wizard/config share these field names
	if n := envInt("port", 0); n > 0 {
		c.ManagePort = n
	}
	if n := envInt("webdav_port", 0); n > 0 {
		c.WebDAV.Port = n
	}
	if v := wizardEnv("media_dir"); v != "" {
		c.WebDAV.Root = v
	}
	if v := wizardEnv("webdav_user"); v != "" {
		c.WebDAV.User = v
	}
	if v := wizardEnv("webdav_pass"); v != "" {
		c.WebDAV.Pass = v
	}
	if v := wizardEnv("manage_user"); v != "" {
		c.ManageUser = v
	}
	if v := wizardEnv("manage_pass"); v != "" {
		c.ManagePass = v
	}
	// Keep the default tunnel's bind port in sync with the WebDAV port.
	if len(c.Tunnels) > 0 && c.Tunnels[0].ID == "tunnel-1" && c.Tunnels[0].BindPort == "16602" {
		c.Tunnels[0].BindPort = strconv.Itoa(c.WebDAV.Port)
	}
	// enable_stun is kept for compatibility with older wizard definitions.
	// 1.4.0 wizards no longer expose it: the defaults are already on, and an
	// unchanged "false" initValue must not silently disable a fresh install.
	if v := wizardEnv("enable_stun"); v != "" && len(c.Tunnels) > 0 {
		on := strings.EqualFold(v, "true")
		c.Tunnels[0].Enable = on
		c.PortMap.Enable = on
		if on {
			c.Tunnels[0].PortMapEnable = true
		} else {
			c.Tunnels[0].PortMapEnable = false
		}
	}
}

// Store is the single source of truth for runtime config, persisted under TRIM_PKGVAR.
type Store struct {
	mu      sync.RWMutex
	path    string
	varDir  string
	appDest string
	cfg     Config
}

func NewStore(varDir, appDest string) *Store {
	return &Store{
		path:    filepath.Join(varDir, "config.json"),
		varDir:  varDir,
		appDest: appDest,
	}
}

func (s *Store) Init(force bool) error {
	_, err := os.Stat(s.path)
	exists := err == nil
	if exists && !force {
		return nil
	}
	c := defaultConfig()
	if !exists {
		applyWizardEnv(&c)
	}
	normalizeConfig(&c)
	s.mu.Lock()
	s.cfg = c
	s.mu.Unlock()
	return s.saveLocked(c)
}

// ApplyWizard updates only wizard-managed fields, preserving everything else.
func (s *Store) ApplyWizard() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.load()
	if err != nil {
		c = defaultConfig()
	}
	applyWizardEnv(&c)
	s.cfg = c
	return s.saveLocked(c)
}

func (s *Store) load() (Config, error) {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return Config{}, err
	}
	c := defaultConfig()
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("config.json 格式错误: %w", err)
	}
	normalizeConfig(&c)
	return c, nil
}

// normalizeConfig fills defaults and migrates configs written by older versions.
func normalizeConfig(c *Config) {
	// Version 4 marks the 1.4.0 "defaults on" config; no field migration is
	// needed, existing explicit choices (including disabled features) win.
	c.Version = 4
	if c.ManagePort == 0 {
		c.ManagePort = 16601
	}
	if c.WebDAV.Port == 0 {
		c.WebDAV.Port = 16602
	}
	if c.WebDAV.Prefix == "" {
		c.WebDAV.Prefix = "/dav"
	}
	if !strings.HasPrefix(c.WebDAV.Prefix, "/") {
		c.WebDAV.Prefix = "/" + c.WebDAV.Prefix
	}
	c.WebDAV.Prefix = strings.TrimRight(c.WebDAV.Prefix, "/")
	if c.WebDAV.TLSPort == 0 {
		c.WebDAV.TLSPort = c.WebDAV.Port + 1
	}
	if c.WebDAV.CertMode == "" {
		c.WebDAV.CertMode = "selfsigned"
	}
	s := &c.Strm
	if s.Protocol == "" {
		s.Protocol = "http"
	}
	if s.HostMode == "" {
		s.HostMode = "stun"
	}
	if s.Exts == "" {
		s.Exts = defaultMediaExts
	}
	if s.ScanInterval <= 0 {
		s.ScanInterval = 30
	}
	if s.TunnelID == "" && len(c.Tunnels) > 0 {
		s.TunnelID = c.Tunnels[0].ID
	}
	if s.PortMode == "" {
		s.PortMode = "stun"
	}
	if c.PortMap.Mode == "" {
		c.PortMap.Mode = "auto"
	}
	if c.PortMap.Lifetime < 60 {
		c.PortMap.Lifetime = 600
	}
	for i := range c.Tunnels {
		if c.Tunnels[i].ForwardTarget == "" {
			// keep pre-1.1 behaviour when an explicit -p was configured
			if c.Tunnels[i].ForwardPort > 0 {
				c.Tunnels[i].ForwardTarget = "custom"
			} else {
				c.Tunnels[i].ForwardTarget = "webdav"
			}
		}
		// A gateway mapping is pointless if natmap still shares the WebDAV
		// listener port, so allocate a dedicated punching port once.
		if c.Tunnels[i].PortMapEnable && c.Tunnels[i].PunchPort == 0 {
			c.Tunnels[i].PunchPort = allocatePunchPort(c)
		}
	}
}

// tunnelNeedsForward reports whether natmap must use -t/-p. A dedicated punch
// port always needs forwarding, otherwise inbound traffic lands on a port
// where no service is listening.
func tunnelNeedsForward(t Tunnel, cfg Config) bool {
	return t.Forward || t.PunchPort > 0 || t.PortMapEnable
}

func allocatePunchPort(c *Config) int {
	used := map[int]bool{c.ManagePort: true, c.WebDAV.Port: true, c.WebDAV.TLSPort: true}
	for _, t := range c.Tunnels {
		if t.PunchPort > 0 {
			used[t.PunchPort] = true
		}
		if n, err := strconv.Atoi(strings.SplitN(t.BindPort, "-", 2)[0]); err == nil && n > 0 {
			used[n] = true
		}
	}
	cand := c.WebDAV.Port + 20000
	if cand > 65000 {
		cand = 39033
	}
	for used[cand] && cand < 65000 {
		cand++
	}
	return cand
}

func (s *Store) Load() (Config, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.load()
}

func (s *Store) Get() Config {
	c, err := s.Load()
	if err != nil {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.cfg
	}
	return c
}

func (s *Store) Save(c Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.Version = 4
	s.cfg = c
	return s.saveLocked(c)
}

func (s *Store) saveLocked(c Config) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
