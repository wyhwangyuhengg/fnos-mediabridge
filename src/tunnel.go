package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type TunnelState struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Enable           bool   `json:"enable"`
	Running          bool   `json:"running"`
	Pid              int    `json:"pid"`
	RestartCount     int    `json:"restart_count"`
	PublicAddr       string `json:"public_addr"`
	PublicPort       string `json:"public_port"`
	IP4P             string `json:"ip4p"`
	PrivatePort      string `json:"private_port"`
	Protocol         string `json:"protocol"`
	PrivateAddr      string `json:"private_addr"`
	UpdatedAt        string `json:"updated_at"`
	LastError        string `json:"last_error"`
	LastScriptTime   string `json:"last_script_time"`
	LastScriptOutput string `json:"last_script_output"`
	Args             string `json:"args"`
	PunchPort        int    `json:"punch_port"`
	PortMapExternal  int    `json:"portmap_external"`
	PortMapOK        bool   `json:"portmap_ok"`
	PortMapError     string `json:"portmap_error"`
}

type tunnelProc struct {
	cfg  Tunnel
	sig  string
	stop chan struct{}
	done chan struct{}
	cmd  *exec.Cmd
	st   TunnelState
}

type TunnelManager struct {
	mu         sync.Mutex
	hookMu     sync.RWMutex
	changeHook func(string)
	varDir     string
	appDest    string
	logger     *Logger
	store      *Store
	procs      map[string]*tunnelProc
	last       map[string]TunnelState // last known mapping, survives proc restarts
	portmap    *PortMapper
}

// SetChangeHook registers a callback invoked (outside the manager lock) whenever
// a natmap notify reports a new public mapping.
func (m *TunnelManager) SetChangeHook(f func(string)) {
	m.hookMu.Lock()
	m.changeHook = f
	m.hookMu.Unlock()
}

func (m *TunnelManager) fireChange(id string) {
	m.hookMu.RLock()
	f := m.changeHook
	m.hookMu.RUnlock()
	if f != nil {
		f(id)
	}
}

// effectiveForwardPort resolves -p according to the selected forward target.
func effectiveForwardPort(t Tunnel, cfg Config) int {
	switch t.ForwardTarget {
	case "public":
		return 0 // natmap: 0 = use the public port
	case "custom":
		return t.ForwardPort
	case "webdav_tls": // feature 1 HTTPS port
		return cfg.WebDAV.TLSPort
	default: // "webdav" (feature 1 HTTP port)
		return cfg.WebDAV.Port
	}
}

// RestoreStates seeds last-known mappings from state/*.env so STRM generation
// works immediately after an app restart, before natmap's next notify.
func (m *TunnelManager) RestoreStates() {
	entries, err := os.ReadDir(m.stateDir())
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".env") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.stateDir(), e.Name()))
		if err != nil {
			continue
		}
		kv := parseEnvFile(string(b))
		id := strings.TrimSuffix(e.Name(), ".env")
		m.last[id] = TunnelState{
			ID: id, PublicAddr: kv["PUBLIC_ADDR"], PublicPort: kv["PUBLIC_PORT"],
			IP4P: kv["IP4P"], PrivatePort: kv["PRIVATE_PORT"],
			Protocol: kv["PROTOCOL"], PrivateAddr: kv["PRIVATE_ADDR"],
			UpdatedAt: kv["UPDATED_AT"],
		}
	}
}

// PublicEndpoint returns the mapped public address/port of a tunnel.
func (m *TunnelManager) PublicEndpoint(id string) (addr, port string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.procs[id]; p != nil && p.st.PublicAddr != "" && p.st.PublicPort != "" {
		return p.st.PublicAddr, p.st.PublicPort
	}
	// A just-restarted natmap has not reported its mapping yet; keep using
	// the last known one so consumers (STRM) don't see a gap.
	if old, ok := m.last[id]; ok {
		return old.PublicAddr, old.PublicPort
	}
	return "", ""
}

func NewTunnelManager(varDir, appDest string, logger *Logger, store *Store, portmap *PortMapper) *TunnelManager {
	return &TunnelManager{
		varDir: varDir, appDest: appDest, logger: logger, store: store, portmap: portmap,
		procs: make(map[string]*tunnelProc),
		last:  make(map[string]TunnelState),
	}
}

func (m *TunnelManager) natmapBin() string  { return filepath.Join(m.appDest, "bin", "natmap") }
func (m *TunnelManager) scriptsDir() string { return filepath.Join(m.varDir, "scripts") }
func (m *TunnelManager) stateDir() string   { return filepath.Join(m.varDir, "state") }

func tunnelSig(t Tunnel) string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Reload reconciles running natmap processes with the desired tunnel config.
func (m *TunnelManager) Reload(cfg Config) { m.reload(cfg, false) }

// ReloadWithRestart forces natmap to re-dial even when its arguments did not
// change. Needed when the gateway mapping moved to a different external port:
// an established STUN connection keeps the old SNAT port until it is rebuilt.
func (m *TunnelManager) ReloadWithRestart(cfg Config) { m.reload(cfg, true) }

func (m *TunnelManager) reload(cfg Config, force bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	want := make(map[string]bool)
	for _, t := range cfg.Tunnels {
		if !t.Enable {
			continue
		}
		want[t.ID] = true
		// Fold resolved punch/forward ports into the signature so that changing
		// the WebDAV port (or enabling a dedicated punch port) restarts natmap.
		sigT := t
		sigT.PunchPort = effectivePunchPort(t, cfg)
		if tunnelNeedsForward(t, cfg) && (t.ForwardTarget == "webdav" || t.ForwardTarget == "webdav_tls") {
			sigT.ForwardPort = effectiveForwardPort(t, cfg)
		}
		sig := tunnelSig(sigT)
		p := m.procs[t.ID]
		if p != nil && p.sig == sig && !force {
			continue // unchanged
		}
		if p != nil {
			m.stopLocked(p)
		}
		if err := m.startLocked(t, cfg, sig); err != nil {
			m.logger.Printf("隧道 [%s] 启动失败: %v", t.Name, err)
		}
	}
	for id, p := range m.procs {
		if !want[id] {
			m.stopLocked(p)
		}
	}
}

func (m *TunnelManager) startLocked(t Tunnel, cfg Config, sig string) error {
	if err := os.MkdirAll(m.scriptsDir(), 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(m.stateDir(), 0755); err != nil {
		return err
	}
	if err := m.writeUserScript(t); err != nil {
		return err
	}
	wrapper := filepath.Join(m.scriptsDir(), "notify-"+t.ID+".sh")
	if err := m.writeWrapper(wrapper, t, cfg); err != nil {
		return err
	}
	if _, err := os.Stat(m.natmapBin()); err != nil {
		return fmt.Errorf("natmap 二进制缺失: %w", err)
	}

	p := &tunnelProc{
		cfg:  t,
		sig:  sig,
		stop: make(chan struct{}),
		done: make(chan struct{}),
		st: TunnelState{
			ID: t.ID, Name: t.Name, Enable: true, Args: strings.Join(m.buildArgs(t, wrapper, cfg), " "),
		},
	}
	p.st.PunchPort = effectivePunchPort(t, cfg)
	if t.PortMapEnable && m.portmap != nil {
		if l, ok := m.portmap.Lease(t.ID); ok {
			p.st.PortMapExternal = l.ExternalPort
			p.st.PortMapOK = l.OK
			p.st.PortMapError = l.Error
		}
	}
	// Inherit the previous mapping so a config restart does not look like a
	// lost tunnel to STRM/UI; a real natmap notify will still update it.
	if old, ok := m.last[t.ID]; ok {
		p.st.PublicAddr = old.PublicAddr
		p.st.PublicPort = old.PublicPort
		p.st.IP4P = old.IP4P
		p.st.PrivatePort = old.PrivatePort
		p.st.Protocol = old.Protocol
		p.st.PrivateAddr = old.PrivateAddr
		p.st.UpdatedAt = old.UpdatedAt
		p.st.LastScriptTime = old.LastScriptTime
	}
	m.procs[t.ID] = p
	go m.run(p, wrapper)
	m.logger.Printf("隧道 [%s] 已启动: natmap %s", t.Name, p.st.Args)
	return nil
}

func (m *TunnelManager) stopLocked(p *tunnelProc) {
	select {
	case <-p.stop:
		return
	default:
		close(p.stop)
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	m.last[p.cfg.ID] = p.st
	delete(m.procs, p.cfg.ID)
	m.logger.Printf("隧道 [%s] 已停止", p.cfg.Name)
}

func (m *TunnelManager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.procs {
		m.stopLocked(p)
	}
}

func (m *TunnelManager) buildArgs(t Tunnel, wrapper string, cfg Config) []string {
	args := []string{"-4"}
	if strings.EqualFold(t.Proto, "udp") {
		args = append(args, "-u")
	}
	if t.Interface != "" {
		args = append(args, "-i", t.Interface)
	}
	if t.StunServer != "" {
		args = append(args, "-s", t.StunServer)
	}
	if !strings.EqualFold(t.Proto, "udp") && t.HTTPServer != "" {
		args = append(args, "-h", t.HTTPServer)
	}
	if t.PunchPort > 0 || t.PortMapEnable {
		// Dedicated punching port: natmap binds it and forwards to WebDAV.
		args = append(args, "-b", strconv.Itoa(effectivePunchPort(t, cfg)))
	} else if t.BindPort != "" {
		args = append(args, "-b", t.BindPort)
	}
	if t.KeepAlive > 0 {
		args = append(args, "-k", strconv.Itoa(t.KeepAlive))
	}
	if t.CheckCycle > 0 {
		args = append(args, "-c", strconv.Itoa(t.CheckCycle))
	}
	if tunnelNeedsForward(t, cfg) {
		ip := t.ForwardIP
		if ip == "" {
			ip = "127.0.0.1"
		}
		args = append(args, "-t", ip, "-p", strconv.Itoa(effectiveForwardPort(t, cfg)))
	}
	for _, a := range strings.Fields(t.ExtraArgs) {
		args = append(args, a)
	}
	args = append(args, "-e", wrapper)
	return args
}

func (m *TunnelManager) run(p *tunnelProc, wrapper string) {
	defer close(p.done)
	backoff := 2 * time.Second
	for {
		select {
		case <-p.stop:
			return
		default:
		}
		logFile, err := os.OpenFile(filepath.Join(m.varDir, "logs", "natmap-"+p.cfg.ID+".log"),
			os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			m.logger.Printf("隧道 [%s] 日志打开失败: %v", p.cfg.Name, err)
		}
		cmd := exec.Command(m.natmapBin(), m.buildArgs(m.procCfg(p), wrapper, m.store.Get())...)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.Env = append(os.Environ(), "MEDIABRIDGE_VAR="+m.varDir)
		if err := cmd.Start(); err != nil {
			m.mu.Lock()
			p.st.Running, p.st.Pid, p.st.LastError = false, 0, err.Error()
			m.mu.Unlock()
			m.logger.Printf("隧道 [%s] natmap 启动失败: %v", p.cfg.Name, err)
		} else {
			m.mu.Lock()
			p.cmd = cmd
			p.st.Running, p.st.Pid, p.st.LastError = true, cmd.Process.Pid, ""
			p.st.RestartCount++
			m.mu.Unlock()
			err = cmd.Wait()
			m.mu.Lock()
			p.st.Running, p.st.Pid = false, 0
			if err != nil {
				p.st.LastError = err.Error()
			}
			m.mu.Unlock()
			if err != nil {
				m.logger.Printf("隧道 [%s] natmap 退出: %v，%v 后重连", p.cfg.Name, err, backoff)
			}
		}
		if logFile != nil {
			_ = logFile.Close()
		}
		select {
		case <-p.stop:
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (m *TunnelManager) writeUserScript(t Tunnel) error {
	body := t.Script
	if body == "" {
		body = defaultNotifyScript
	}
	if !strings.HasPrefix(body, "#!") {
		body = "#!/bin/sh\n" + body
	}
	// enforce LF for shell scripts
	body = strings.ReplaceAll(body, "\r\n", "\n")
	return os.WriteFile(filepath.Join(m.scriptsDir(), "user-"+t.ID+".sh"), []byte(body), 0755)
}

func (m *TunnelManager) writeWrapper(path string, t Tunnel, cfg Config) error {
	prefix := cfg.WebDAV.Prefix
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix = strings.TrimRight(prefix, "/") + "/"
	scheme := strings.ToLower(strings.TrimSpace(cfg.Strm.Protocol))
	if scheme != "https" {
		scheme = "http"
	}
	body := fmt.Sprintf(`#!/bin/sh
# MediaBridge generated - DO NOT EDIT
VAR=%q
ID=%q
PREFIX=%q
mkdir -p "$VAR/state" "$VAR/logs"
cat > "$VAR/state/$ID.env" <<EOF
PUBLIC_ADDR="$1"
PUBLIC_PORT="$2"
IP4P="$3"
PRIVATE_PORT="$4"
PROTOCOL="$5"
PRIVATE_ADDR="$6"
UPDATED_AT="$(date +%%s)"
EOF
export MEDIABRIDGE_VAR="$VAR"
export MEDIABRIDGE_TUNNEL_ID="$ID"
export MEDIABRIDGE_TUNNEL_NAME=%q
export MEDIABRIDGE_PUBLIC_ADDR="$1"
export MEDIABRIDGE_PUBLIC_PORT="$2"
export MEDIABRIDGE_IP4P="$3"
export MEDIABRIDGE_PRIVATE_PORT="$4"
export MEDIABRIDGE_PROTOCOL="$5"
export MEDIABRIDGE_PRIVATE_ADDR="$6"
export MEDIABRIDGE_WEBDAV_PORT=%q
export MEDIABRIDGE_STRM_SCHEME=%q
export MEDIABRIDGE_WEBDAV_URL=""
if [ -n "$1" ] && [ -n "$2" ]; then export MEDIABRIDGE_WEBDAV_URL="%s://$1:$2$PREFIX"; fi
USER="$VAR/scripts/user-$ID.sh"
if [ -f "$USER" ]; then
  timeout 120 "$USER" "$1" "$2" "$3" "$4" "$5" "$6" >> "$VAR/logs/script-$ID.log" 2>&1
  echo "$? $(date '+%%F %%T')" > "$VAR/state/$ID.script"
fi
`, m.varDir, t.ID, prefix, t.Name, strconv.Itoa(cfg.WebDAV.Port), scheme, scheme)
	return os.WriteFile(path, []byte(body), 0755)
}

func (m *TunnelManager) States() []TunnelState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TunnelState, 0, len(m.procs))
	for _, p := range m.procs {
		out = append(out, p.st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// PollStates reads .env files written by natmap notify wrappers.
func (m *TunnelManager) PollStates() {
	entries, err := os.ReadDir(m.stateDir())
	if err != nil {
		return
	}
	m.mu.Lock()
	changed := make([]string, 0)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".env") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".env")
		p := m.procs[id]
		if p == nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.stateDir(), e.Name()))
		if err != nil {
			continue
		}
		kv := parseEnvFile(string(b))
		if kv["UPDATED_AT"] == p.st.UpdatedAt {
			continue
		}
		p.st.PublicAddr = kv["PUBLIC_ADDR"]
		p.st.PublicPort = kv["PUBLIC_PORT"]
		p.st.IP4P = kv["IP4P"]
		p.st.PrivatePort = kv["PRIVATE_PORT"]
		p.st.Protocol = kv["PROTOCOL"]
		p.st.PrivateAddr = kv["PRIVATE_ADDR"]
		p.st.UpdatedAt = kv["UPDATED_AT"]
		m.logger.Printf("隧道 [%s] 公网映射: %s:%s (%s) IP4P=%s",
			p.st.Name, p.st.PublicAddr, p.st.PublicPort, p.st.Protocol, p.st.IP4P)
		if b, err := os.ReadFile(filepath.Join(m.stateDir(), id+".script")); err == nil {
			parts := strings.Fields(string(b))
			if len(parts) >= 3 {
				p.st.LastScriptTime = parts[1] + " " + parts[2] + " (exit " + parts[0] + ")"
			}
		}
		m.last[id] = p.st
		changed = append(changed, id)
	}
	m.mu.Unlock()
	// Hooks run outside the manager lock so they may safely query tunnel states.
	for _, id := range changed {
		m.fireChange(id)
	}
}

func parseEnvFile(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexByte(line, '=')
		if i <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:i])
		v := strings.TrimSpace(line[i+1:])
		v = strings.Trim(v, `"`)
		out[k] = v
	}
	return out
}

// RefreshScript rewrites the on-disk user script without restarting natmap,
// so editing a trigger script never interrupts an established tunnel.
// It also updates the in-memory snapshot: /api/tunnels/<id>/test used to
// rewrite the script from the stale startup copy and silently undo edits.
func (m *TunnelManager) RefreshScript(id, script string) error {
	m.mu.Lock()
	p := m.procs[id]
	var t Tunnel
	if p != nil {
		p.cfg.Script = script
		t = p.cfg
	}
	m.mu.Unlock()
	if p == nil {
		return nil // disabled tunnel: script is written when it starts
	}
	return m.writeUserScript(t)
}

func (m *TunnelManager) procCfg(p *tunnelProc) Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return p.cfg
}

// RunScript executes a tunnel's user script manually (test button).
func (m *TunnelManager) RunScript(id string, args []string) (string, error) {
	m.mu.Lock()
	p := m.procs[id]
	m.mu.Unlock()
	if p == nil {
		return "", fmt.Errorf("隧道未启用或不存在")
	}
	// Use the script already on disk (written by /script or at startup);
	// do NOT rewrite it from the in-memory config, which may be stale.
	t := m.procCfg(p)
	st := m.stateFor(id)
	for len(args) < 6 {
		args = append(args, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(m.scriptsDir(), "user-"+id+".sh"), args...)
	cfg := m.store.Get()
	prefix := strings.TrimRight(cfg.WebDAV.Prefix, "/") + "/"
	scheme := strings.ToLower(strings.TrimSpace(cfg.Strm.Protocol))
	if scheme != "https" {
		scheme = "http"
	}
	url := ""
	if st.PublicAddr != "" && st.PublicPort != "" {
		url = scheme + "://" + st.PublicAddr + ":" + st.PublicPort + prefix
	}
	cmd.Env = append(os.Environ(),
		"MEDIABRIDGE_VAR="+m.varDir,
		"MEDIABRIDGE_TUNNEL_ID="+id,
		"MEDIABRIDGE_TUNNEL_NAME="+t.Name,
		"MEDIABRIDGE_PUBLIC_ADDR="+st.PublicAddr,
		"MEDIABRIDGE_PUBLIC_PORT="+st.PublicPort,
		"MEDIABRIDGE_IP4P="+st.IP4P,
		"MEDIABRIDGE_PRIVATE_PORT="+st.PrivatePort,
		"MEDIABRIDGE_PROTOCOL="+st.Protocol,
		"MEDIABRIDGE_PRIVATE_ADDR="+st.PrivateAddr,
		"MEDIABRIDGE_WEBDAV_PORT="+strconv.Itoa(cfg.WebDAV.Port),
		"MEDIABRIDGE_WEBDAV_URL="+url,
	)
	out, err := cmd.CombinedOutput()
	if len(out) > 8000 {
		out = out[:8000]
	}
	if err != nil {
		return string(out), fmt.Errorf("脚本执行失败: %w", err)
	}
	return string(out), nil
}

func (m *TunnelManager) stateFor(id string) TunnelState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.procs[id]; p != nil {
		return p.st
	}
	return TunnelState{}
}
