package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// PortMapConfig holds the global (gateway level) settings for the middle-NAT
// mapping layer. Individual tunnels opt in with Tunnel.PortMapEnable.
type PortMapConfig struct {
	Enable   bool   `json:"enable"`
	Mode     string `json:"mode"`     // auto | natpmp | pcp
	Gateway  string `json:"gateway"`  // empty = default gateway from /proc/net/route
	Lifetime int    `json:"lifetime"` // seconds
}

// PortMapLease is the runtime view of one gateway mapping.
type PortMapLease struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Enable       bool      `json:"enable"`
	Protocol     string    `json:"protocol"`
	Mode         string    `json:"mode"`
	Gateway      string    `json:"gateway"`
	PunchPort    int       `json:"punch_port"`
	ExternalPort int       `json:"external_port"`
	OK           bool      `json:"ok"`
	Error        string    `json:"error"`
	Verified     bool      `json:"verified"`    // rule confirmed in the gateway's live table
	VerifyNote   string    `json:"verify_note"` // why it is / is not effective
	Expires      time.Time `json:"-"`
	LastRenew    time.Time `json:"-"`
}

type portMapLeaseView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Enable       bool   `json:"enable"`
	Protocol     string `json:"protocol"`
	Mode         string `json:"mode"`
	Gateway      string `json:"gateway"`
	PunchPort    int    `json:"punch_port"`
	ExternalPort int    `json:"external_port"`
	OK           bool   `json:"ok"`
	Error        string `json:"error"`
	Verified     bool   `json:"verified"`
	VerifyNote   string `json:"verify_note"`
	Expires      string `json:"expires"`
	LastRenew    string `json:"last_renew"`
}

type PortMapper struct {
	mu     sync.Mutex
	logger *Logger
	leases map[string]*PortMapLease
	stop   chan struct{}
	done   chan struct{}
}

func NewPortMapper(logger *Logger) *PortMapper {
	return &PortMapper{logger: logger, leases: map[string]*PortMapLease{}, stop: make(chan struct{}), done: make(chan struct{})}
}

// Start periodically renews leases before they expire. Reconcile is also
// called synchronously from App.apply() before natmap processes are started.
func (p *PortMapper) Start(getCfg func() Config) {
	go func() {
		defer close(p.done)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
				p.Reconcile(getCfg())
			}
		}
	}()
}

func (p *PortMapper) Stop() {
	select {
	case <-p.stop:
		return
	default:
		close(p.stop)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, l := range p.leases {
		p.deleteLeaseLocked(l)
		delete(p.leases, id)
	}
}

type desiredLease struct {
	id, name, proto, gateway, mode string
	punch, external, lifetime      int
}

func desiredLeases(cfg Config) []desiredLease {
	if !cfg.PortMap.Enable {
		return nil
	}
	gw := strings.TrimSpace(cfg.PortMap.Gateway)
	if gw == "" {
		gw = defaultGateway()
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.PortMap.Mode))
	if mode == "" {
		mode = "auto"
	}
	life := cfg.PortMap.Lifetime
	if life < 60 {
		life = 600
	}
	var out []desiredLease
	for _, t := range cfg.Tunnels {
		if !t.Enable || !t.PortMapEnable {
			continue
		}
		proto := t.Proto
		if strings.EqualFold(proto, "udp") {
			proto = "udp"
		} else {
			proto = "tcp"
		}
		out = append(out, desiredLease{
			id: t.ID, name: t.Name, proto: proto, gateway: gw, mode: mode,
			punch: effectivePunchPort(t, cfg), external: t.PortMapExternal, lifetime: life,
		})
	}
	return out
}

// Reconcile makes the live leases match the config: removes stale ones and
// renews/re-requests ones that are missing, changed or about to expire.
func (p *PortMapper) Reconcile(cfg Config) {
	want := map[string]desiredLease{}
	for _, d := range desiredLeases(cfg) {
		want[d.id] = d
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, l := range p.leases {
		if _, ok := want[id]; !ok {
			p.deleteLeaseLocked(l)
			delete(p.leases, id)
			p.logger.Printf("端口映射 [%s] 已释放", l.Name)
		}
	}
	for id, d := range want {
		l := p.leases[id]
		renew := l == nil || !l.OK || l.PunchPort != d.punch || l.Gateway != d.gateway ||
			l.Protocol != d.proto || (d.external > 0 && l.ExternalPort != d.external) ||
			time.Now().After(l.Expires.Add(-time.Duration(d.lifetime/3)*time.Second))
		// If the gateway never confirmed our rule, keep trying — but not on
		// every 30s tick, otherwise an unavailable IGD would cause churn.
		if !renew && !l.Verified && time.Since(l.LastRenew) > 60*time.Second {
			renew = true
		}
		if !renew {
			continue
		}
		p.requestLocked(d, l)
	}
}

// mapOnce performs one NAT-PMP/PCP request. ext is the external port the
// gateway reported back (may differ from the suggested port).
func (p *PortMapper) mapOnce(d desiredLease, mode string, suggested int) (int, int, string, error) {
	var ext, granted int
	var used string
	var err error
	switch mode {
	case "pcp":
		ext, granted, err = pcpMap(d.gateway, d.proto, d.punch, suggested, d.lifetime)
		used = "pcp"
	default:
		ext, granted, err = natPMPMap(d.gateway, d.proto, d.punch, suggested, d.lifetime)
		used = "natpmp"
	}
	return ext, granted, used, err
}

func (p *PortMapper) dropMapping(d desiredLease, mode string, ext int) {
	if ext <= 0 {
		return
	}
	switch mode {
	case "pcp":
		_, _, _ = pcpMap(d.gateway, d.proto, d.punch, ext, 0)
	default:
		_, _, _ = natPMPMap(d.gateway, d.proto, d.punch, ext, 0)
	}
}

// pickFreeExternal chooses a port absent from the gateway's live rule table,
// so another program cannot silently own the port NAT-PMP reported to us.
// punch is the local hole-punching port: an external port equal to it makes
// miniupnpd's SNAT unstable (observed as "40020/tcp -> :40020" dropping after
// a STUN refresh), so it is always excluded.
func pickFreeExternal(mappings []GatewayMapping, proto string, avoid, punch int) int {
	used := usedExternals(mappings, proto)
	for port := 40000; port < 41000; port++ {
		if port != avoid && port != punch && !used[port] {
			return port
		}
	}
	return 0
}

func verifyLease(snap GatewaySnapshot, ext int, d desiredLease, localIP string) (bool, string) {
	if !snap.Available {
		return false, "无法回查网关规则：" + snap.Error
	}
	if ruleExists(snap.Mappings, ext, d.proto, localIP, d.punch) {
		return true, "网关规则已确认生效"
	}
	if busy, who := occupiedExternal(snap.Mappings, ext, d.proto, localIP, d.punch); busy {
		return false, fmt.Sprintf("外部端口 %d 已被 %s 占用，规则未生效", ext, who)
	}
	return false, fmt.Sprintf("网关映射表中未找到 %d/%s -> 本机:%d（申请可能被拒绝）", ext, d.proto, d.punch)
}

func (p *PortMapper) requestLocked(d desiredLease, old *PortMapLease) {
	suggested := d.external
	// Only inherit the previously assigned port when the user asked the
	// gateway to choose (0). An explicit configured port must win, otherwise
	// changing it in the UI has no effect on renewal.
	if suggested == 0 && old != nil && old.ExternalPort > 0 {
		suggested = old.ExternalPort
	}
	localIP := ""
	if ip := localIPv4For(d.gateway).To4(); ip != nil {
		localIP = ip.String()
	}
	// Pre-flight: the gateway's live table is authoritative. If the desired
	// port is already taken by qBittorrent/Lucky/etc., pick a free one first.
	snap := gatewaySnapshot(d.gateway, false)
	if snap.Available {
		if suggested == 0 || suggested == d.punch {
			// Pre-select a verified-free external port instead of letting the
			// gateway hand out a random (possibly occupied or same) one.
			if free := pickFreeExternal(snap.Mappings, d.proto, suggested, d.punch); free > 0 {
				p.logger.Printf("端口映射 [%s] 自动选用空闲网关外部端口 %d（打洞端口 %d）", d.name, free, d.punch)
				suggested = free
			}
		} else if busy, who := occupiedExternal(snap.Mappings, suggested, d.proto, localIP, d.punch); busy {
			if free := pickFreeExternal(snap.Mappings, d.proto, suggested, d.punch); free > 0 {
				p.logger.Printf("端口映射 [%s] 端口 %d 已被 %s 占用，改用空闲端口 %d", d.name, suggested, who, free)
				suggested = free
			}
		}
	}
	mode := d.mode
	if mode == "auto" {
		mode = "natpmp"
	}
	var ext, granted int
	var used string
	var err error
	verified := false
	note := ""
	for attempt := 0; attempt < 4; attempt++ {
		ext, granted, used, err = p.mapOnce(d, mode, suggested)
		if err != nil || ext == 0 {
			// auto: fall back to PCP when NAT-PMP itself fails
			if d.mode == "auto" && mode == "natpmp" && attempt < 3 {
				mode = "pcp"
				continue
			}
			break
		}
		post := gatewaySnapshot(d.gateway, true)
		verified, note = verifyLease(post, ext, d, localIP)
		if verified || !post.Available {
			break
		}
		p.logger.Printf("端口映射 [%s] 校验未通过: %s", d.name, note)
		if attempt == 3 {
			break
		}
		// Some gateways (miniupnpd) ignore NAT-PMP's suggested external port
		// and hand out an already-occupied one from a small pool. PCP honours
		// the internal port and can allocate a usable external port instead.
		if d.mode == "auto" && mode == "natpmp" {
			mode = "pcp"
			p.logger.Printf("端口映射 [%s] NAT-PMP 分配端口不可用，改用 PCP 重新申请", d.name)
		}
		free := pickFreeExternal(post.Mappings, d.proto, ext, d.punch)
		if free <= 0 {
			break
		}
		p.dropMapping(d, used, ext)
		suggested = free
	}
	if granted < 10 {
		granted = d.lifetime
	}
	l := &PortMapLease{
		ID: d.id, Name: d.name, Enable: true, Protocol: d.proto, Mode: used,
		Gateway: d.gateway, PunchPort: d.punch, ExternalPort: ext,
		Verified: verified, VerifyNote: note,
	}
	if err != nil || ext == 0 {
		l.OK = false
		if err != nil {
			l.Error = err.Error()
		} else {
			l.Error = "网关未返回外部端口"
		}
		p.logger.Printf("端口映射 [%s] 申请失败 (%s, %s:%d -> %d): %s",
			d.name, used, d.gateway, ext, d.punch, l.Error)
	} else {
		l.OK = true
		l.Expires = time.Now().Add(time.Duration(granted) * time.Second)
		l.LastRenew = time.Now()
		p.logger.Printf("端口映射 [%s] 已建立: %s %s:%d -> 本机:%d (租期 %ds, %s, 网关确认=%v %s)",
			d.name, d.proto, d.gateway, ext, d.punch, granted, used, verified, note)
	}
	p.leases[d.id] = l
}

func (p *PortMapper) deleteLeaseLocked(l *PortMapLease) {
	if !l.OK || l.ExternalPort == 0 {
		return
	}
	// lifetime 0 deletes the mapping; best effort, gateway may have rebooted.
	switch l.Mode {
	case "pcp":
		_, _, _ = pcpMap(l.Gateway, l.Protocol, l.PunchPort, l.ExternalPort, 0)
	default:
		_, _, _ = natPMPMap(l.Gateway, l.Protocol, l.PunchPort, l.ExternalPort, 0)
	}
}

// Lease returns a copy of one tunnel's lease (safe to call while holding the
// TunnelManager lock; PortMapper never calls back into TunnelManager).
func (p *PortMapper) Lease(id string) (PortMapLease, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.leases[id]
	if !ok {
		return PortMapLease{}, false
	}
	return *l, true
}

// Ports returns the currently assigned external port for every lease. It is
// used to detect that a mapping moved, which requires natmap to re-dial.
func (p *PortMapper) Ports() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.leases))
	for id, l := range p.leases {
		if l.OK {
			out[id] = l.ExternalPort
		}
	}
	return out
}

// Status renders the /api/portmap/status payload.
func (p *PortMapper) Status(cfg Config) map[string]interface{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	gw := strings.TrimSpace(cfg.PortMap.Gateway)
	if gw == "" {
		gw = defaultGateway()
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.PortMap.Mode))
	if mode == "" {
		mode = "auto"
	}
	life := cfg.PortMap.Lifetime
	if life < 60 {
		life = 600
	}
	items := make([]portMapLeaseView, 0, len(p.leases))
	for id, l := range p.leases {
		items = append(items, leaseView(id, l))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return map[string]interface{}{
		"enable": cfg.PortMap.Enable, "mode": mode,
		"gateway": gw, "detected_gateway": defaultGateway(),
		"lifetime": life, "items": items,
		// Live rule table read back from the gateway (what Lucky shows as
		// the randomly assigned middle-NAT port). Empty when IGD is absent.
		"gateway_rules": gatewaySnapshot(gw, false),
	}
}

// Renew forces all desired leases to be re-requested.
func (p *PortMapper) Renew(cfg Config) map[string]interface{} {
	p.mu.Lock()
	for id := range p.leases {
		delete(p.leases, id)
	}
	p.mu.Unlock()
	if gw := gatewayAddr(cfg); gw != "" {
		gatewaySnapshot(gw, true)
	}
	p.Reconcile(cfg)
	return p.Status(cfg)
}

func gatewayAddr(cfg Config) string {
	if gw := strings.TrimSpace(cfg.PortMap.Gateway); gw != "" {
		return gw
	}
	return defaultGateway()
}

func leaseView(id string, l *PortMapLease) portMapLeaseView {
	v := portMapLeaseView{
		ID: id, Name: l.Name, Enable: l.Enable, Protocol: l.Protocol, Mode: l.Mode,
		Gateway: l.Gateway, PunchPort: l.PunchPort, ExternalPort: l.ExternalPort,
		OK: l.OK, Error: l.Error, Verified: l.Verified, VerifyNote: l.VerifyNote,
	}
	if !l.Expires.IsZero() {
		v.Expires = l.Expires.Format("2006-01-02 15:04:05")
	}
	if !l.LastRenew.IsZero() {
		v.LastRenew = l.LastRenew.Format("2006-01-02 15:04:05")
	}
	return v
}

/* ---------- NAT-PMP (RFC 6886) ---------- */

func pmpExchange(gateway string, req []byte) ([]byte, error) {
	if gateway == "" {
		return nil, fmt.Errorf("未找到上级网关地址")
	}
	addr := net.JoinHostPort(gateway, "5351")
	var lastErr error
	timeout := 400 * time.Millisecond
	for i := 0; i < 3; i++ {
		c, err := net.DialTimeout("udp", addr, 2*time.Second)
		if err != nil {
			return nil, fmt.Errorf("连接网关 %s 失败: %w", addr, err)
		}
		_ = c.SetDeadline(time.Now().Add(timeout))
		_, err = c.Write(req)
		if err == nil {
			buf := make([]byte, 256)
			n, err := c.Read(buf)
			if err == nil && n >= 8 {
				_ = c.Close()
				return buf[:n], nil
			}
			if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("响应过短")
			}
		} else {
			lastErr = err
		}
		_ = c.Close()
		timeout *= 2
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("无响应")
	}
	return nil, fmt.Errorf("网关 %s 未响应 NAT-PMP/PCP: %w", addr, lastErr)
}

func natPMPMap(gateway, proto string, internal, suggested, lifetime int) (int, int, error) {
	// RFC 6886 §3.3: opcode 1 = Map UDP, 2 = Map TCP. Getting these backwards
	// makes the gateway happily create a UDP rule while replying "success" to
	// a TCP request, which looks like a working lease but never lets TCP in.
	op := byte(2) // TCP
	if strings.EqualFold(proto, "udp") {
		op = 1
	}
	req := make([]byte, 12)
	req[0], req[1] = 0, op
	binary.BigEndian.PutUint16(req[4:6], uint16(internal))
	binary.BigEndian.PutUint16(req[6:8], uint16(suggested))
	binary.BigEndian.PutUint32(req[8:12], uint32(lifetime))
	resp, err := pmpExchange(gateway, req)
	if err != nil {
		return 0, 0, err
	}
	if len(resp) < 16 || resp[0] != 0 {
		return 0, 0, fmt.Errorf("NAT-PMP 响应格式无效")
	}
	if resp[1] != 128+op {
		return 0, 0, fmt.Errorf("NAT-PMP 响应 opcode 不匹配（期望 %d，实得 %d）", 128+op, resp[1])
	}
	code := binary.BigEndian.Uint16(resp[2:4])
	if code != 0 {
		return 0, 0, fmt.Errorf("NAT-PMP 错误码 %d", code)
	}
	return int(binary.BigEndian.Uint16(resp[10:12])), int(binary.BigEndian.Uint32(resp[12:16])), nil
}

/* ---------- PCP (RFC 6887) ---------- */

func pcpMap(gateway, proto string, internal, suggested, lifetime int) (int, int, error) {
	localIP := localIPv4For(gateway)
	nonce := make([]byte, 12)
	_, _ = rand.Read(nonce)
	req := make([]byte, 60)
	req[0], req[1] = 2, 1 // version 2, MAP opcode
	binary.BigEndian.PutUint32(req[4:8], uint32(lifetime))
	// PCP client IP as IPv4-mapped IPv6 ::ffff:a.b.c.d
	req[18], req[19] = 0xff, 0xff
	if v4 := localIP.To4(); v4 != nil {
		copy(req[20:24], v4)
	}
	copy(req[24:36], nonce)
	protoNum := byte(6)
	if strings.EqualFold(proto, "udp") {
		protoNum = 17
	}
	req[36] = protoNum
	binary.BigEndian.PutUint16(req[40:42], uint16(internal))
	binary.BigEndian.PutUint16(req[42:44], uint16(suggested))
	// bytes 44..59: suggested external IP (all zero = gateway decides)
	resp, err := pmpExchange(gateway, req)
	if err != nil {
		return 0, 0, err
	}
	if len(resp) < 60 || resp[0] != 2 {
		return 0, 0, fmt.Errorf("PCP 响应格式无效")
	}
	if resp[3] != 0 {
		return 0, 0, fmt.Errorf("PCP 结果码 %d", resp[3])
	}
	return int(binary.BigEndian.Uint16(resp[42:44])), int(binary.BigEndian.Uint32(resp[4:8])), nil
}

func localIPv4For(gateway string) net.IP {
	c, err := net.Dial("udp", net.JoinHostPort(gateway, "5351"))
	if err != nil {
		return net.IPv4zero
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP
	}
	return net.IPv4zero
}

/* ---------- gateway discovery ---------- */

// defaultGateway reads the IPv4 default route from /proc/net/route.
func defaultGateway() string {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		var gw uint32
		if _, err := fmt.Sscanf(fields[2], "%X", &gw); err != nil || gw == 0 {
			continue
		}
		ip := net.IPv4(byte(gw), byte(gw>>8), byte(gw>>16), byte(gw>>24))
		return ip.String()
	}
	return ""
}
