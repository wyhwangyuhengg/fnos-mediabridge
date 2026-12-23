package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GatewayMapping is a port forwarding rule that actually exists on the upper
// gateway (read back via UPnP IGD). NAT-PMP/PCP responses can claim success
// even when the suggested external port is already taken by another program,
// so this is the authoritative view — the same thing Lucky displays.
type GatewayMapping struct {
	Index          int    `json:"index"`
	ExternalPort   int    `json:"external_port"`
	InternalClient string `json:"internal_client"`
	InternalPort   int    `json:"internal_port"`
	Protocol       string `json:"protocol"`
	Description    string `json:"description"`
	Enabled        bool   `json:"enabled"`
}

// GatewaySnapshot is the cached view of the gateway's live rule table.
type GatewaySnapshot struct {
	Available  bool             `json:"available"`
	ControlURL string           `json:"control_url"`
	ExternalIP string           `json:"external_ip"`
	Mappings   []GatewayMapping `json:"mappings"`
	Error      string           `json:"error"`
	CheckedAt  string           `json:"checked_at"`
}

type upnpControl struct {
	URL     string
	Service string
}

var (
	gwCacheMu sync.Mutex
	gwCache   = map[string]struct {
		snap GatewaySnapshot
		at   time.Time
	}{}
)

const gwCacheTTL = 15 * time.Second

// gatewaySnapshot returns the gateway's live rule table, cached briefly so
// polling the status page does not hammer miniupnpd with SOAP requests.
func gatewaySnapshot(gateway string, force bool) GatewaySnapshot {
	gwCacheMu.Lock()
	c, hit := gwCache[gateway]
	gwCacheMu.Unlock()
	if hit && !force && time.Since(c.at) < gwCacheTTL {
		return c.snap
	}
	snap := probeGateway(gateway)
	gwCacheMu.Lock()
	gwCache[gateway] = struct {
		snap GatewaySnapshot
		at   time.Time
	}{snap, time.Now()}
	gwCacheMu.Unlock()
	return snap
}

func probeGateway(gateway string) GatewaySnapshot {
	s := GatewaySnapshot{CheckedAt: time.Now().Format("2006-01-02 15:04:05"), Mappings: []GatewayMapping{}}
	ctl, err := discoverUPnP(gateway)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	s.ControlURL = ctl.URL
	s.Available = true
	if ip, err := soapCall(ctl, "GetExternalIPAddress", ""); err == nil {
		s.ExternalIP = xmlField(ip, "NewExternalIPAddress")
	}
	mappings, err := enumMappings(ctl)
	if err != nil {
		if s.Error == "" {
			s.Error = err.Error()
		}
		return s
	}
	s.Mappings = mappings
	return s
}

var (
	reService    = regexp.MustCompile(`(?s)<service>(.*?)</service>`)
	reControlURL = regexp.MustCompile(`<controlURL>\s*([^<]+?)\s*</controlURL>`)
	reServiceTyp = regexp.MustCompile(`<serviceType>\s*([^<]+?)\s*</serviceType>`)
)

// discoverUPnP locates the IGD control URL. Direct HTTP probing is tried
// first (works on miniupnpd/iStoreOS), SSDP M-SEARCH is the fallback.
func discoverUPnP(gateway string) (upnpControl, error) {
	if gateway == "" {
		return upnpControl{}, fmt.Errorf("未找到上级网关地址")
	}
	ports := []string{"5000", "1900", "52881", "49152", "80"}
	for _, port := range ports {
		base := "http://" + net.JoinHostPort(gateway, port)
		for _, path := range []string{"/rootDesc.xml", "/desc.xml"} {
			body, err := httpGetDirect(base + path)
			if err != nil {
				continue
			}
			if c, ok := parseUPnPDesc(body, base); ok {
				return c, nil
			}
		}
	}
	for _, loc := range ssdpLocations() {
		body, err := httpGetDirect(loc)
		if err != nil {
			continue
		}
		base := loc[:strings.LastIndex(loc, "/")]
		if c, ok := parseUPnPDesc(body, base); ok {
			return c, nil
		}
	}
	return upnpControl{}, fmt.Errorf("网关 %s 未发现 UPnP IGD 描述（不影响 NAT-PMP/PCP 申请，但无法回查真实规则）", gateway)
}

func parseUPnPDesc(body, base string) (upnpControl, bool) {
	for _, m := range reService.FindAllStringSubmatch(body, -1) {
		block := m[1]
		if !strings.Contains(block, "WANIPConnection") && !strings.Contains(block, "WANPPPConnection") {
			continue
		}
		ctl := reControlURL.FindStringSubmatch(block)
		svc := reServiceTyp.FindStringSubmatch(block)
		if ctl == nil || svc == nil {
			continue
		}
		u := strings.TrimSpace(ctl[1])
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			// absolute
		} else if strings.HasPrefix(u, "/") {
			u = base + u
		} else {
			u = base + "/" + u
		}
		return upnpControl{URL: u, Service: strings.TrimSpace(svc[1])}, true
	}
	return upnpControl{}, false
}

func ssdpLocations() []string {
	c, err := net.DialTimeout("udp4", "239.255.255.250:1900", 500*time.Millisecond)
	if err != nil {
		return nil
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(1200 * time.Millisecond))
	msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\n" +
		"MAN: \"ssdp:discover\"\r\nMX: 1\r\n" +
		"ST: urn:schemas-upnp-org:service:WANIPConnection:1\r\n\r\n"
	if _, err := c.Write([]byte(msg)); err != nil {
		return nil
	}
	var out []string
	buf := make([]byte, 2048)
	for {
		n, err := c.Read(buf)
		if err != nil {
			break
		}
		if m := regexp.MustCompile(`(?i)LOCATION:\s*(\S+)`).FindStringSubmatch(string(buf[:n])); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

var soapClient = &http.Client{
	Timeout: 3 * time.Second,
	Transport: &http.Transport{
		Proxy:       nil, // never route LAN gateway traffic through an HTTP proxy
		DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext,
	},
}

func httpGetDirect(url string) (string, error) {
	r, err := soapClient.Get(url)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d", r.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 256*1024))
	return string(b), err
}

func soapCall(c upnpControl, action, inner string) (string, error) {
	env := `<?xml version="1.0"?>` +
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">` +
		`<s:Body><u:` + action + ` xmlns:u="` + c.Service + `">` + inner + `</u:` + action + `></s:Body></s:Envelope>`
	req, err := http.NewRequest("POST", c.URL, strings.NewReader(env))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+c.Service+`#`+action+`"`)
	resp, err := soapClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	body := string(b)
	if resp.StatusCode != 200 {
		return body, fmt.Errorf("SOAP %s HTTP %d", action, resp.StatusCode)
	}
	return body, err
}

func xmlField(body, name string) string {
	m := regexp.MustCompile(`<` + name + `>\s*([^<]*?)\s*</` + name + `>`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

func xmlInt(body, name string) int {
	v, _ := strconv.Atoi(xmlField(body, name))
	return v
}

func enumMappings(c upnpControl) ([]GatewayMapping, error) {
	var out []GatewayMapping
	for i := 0; i < 64; i++ {
		body, err := soapCall(c, "GetGenericPortMappingEntry",
			"<NewPortMappingIndex>"+strconv.Itoa(i)+"</NewPortMappingIndex>")
		if err != nil {
			if len(out) > 0 {
				break // end of table is reported as a SOAP fault
			}
			return nil, err
		}
		if !strings.Contains(body, "NewExternalPort") {
			break
		}
		out = append(out, GatewayMapping{
			Index:          i,
			ExternalPort:   xmlInt(body, "NewExternalPort"),
			InternalClient: xmlField(body, "NewInternalClient"),
			InternalPort:   xmlInt(body, "NewInternalPort"),
			Protocol:       strings.ToLower(xmlField(body, "NewProtocol")),
			Description:    xmlField(body, "NewPortMappingDescription"),
			Enabled:        xmlInt(body, "NewEnabled") != 0,
		})
	}
	return out, nil
}

// occupiedExternal reports whether (external, proto) is used by a rule that
// does NOT point at localIP:internalPort.
func occupiedExternal(mappings []GatewayMapping, external int, proto, localIP string, internal int) (bool, string) {
	p := strings.ToLower(proto)
	for _, m := range mappings {
		if m.ExternalPort != external || strings.ToLower(m.Protocol) != p || !m.Enabled {
			continue
		}
		if m.InternalPort == internal && (m.InternalClient == localIP || localIP == "" || m.InternalClient == "") {
			continue // our own rule
		}
		return true, fmt.Sprintf("%s:%d (%s)", m.InternalClient, m.InternalPort, m.Description)
	}
	return false, ""
}

// ruleExists reports whether the exact rule (external, proto -> localIP:internal) exists.
func ruleExists(mappings []GatewayMapping, external int, proto, localIP string, internal int) bool {
	for _, m := range mappings {
		if m.ExternalPort == external && strings.EqualFold(m.Protocol, proto) &&
			m.InternalPort == internal && m.Enabled &&
			(m.InternalClient == localIP || localIP == "") {
			return true
		}
	}
	return false
}

func usedExternals(mappings []GatewayMapping, proto string) map[int]bool {
	used := map[int]bool{}
	for _, m := range mappings {
		if strings.EqualFold(m.Protocol, proto) {
			used[m.ExternalPort] = true
		}
	}
	return used
}
