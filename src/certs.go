package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ensureSelfSigned returns a usable cert/key pair, generating one when the
// requested SAN list changes or the files are missing. The pair is persisted
// under TRIM_PKGVAR/certs so it survives restarts and upgrades.
func ensureSelfSigned(varDir string, extra []string) (certPath, keyPath string, err error) {
	dir := filepath.Join(varDir, "certs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	certPath = filepath.Join(dir, "selfsigned.crt")
	keyPath = filepath.Join(dir, "selfsigned.key")
	sanPath := filepath.Join(dir, "san.txt")

	dns, ips := sanLists(extra)
	sig := strings.Join(dns, ",") + "|" + fmt.Sprint(ips)
	if b, e := os.ReadFile(sanPath); e == nil && string(b) == sig {
		if _, e1 := tls.LoadX509KeyPair(certPath, keyPath); e1 == nil {
			return certPath, keyPath, nil
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "MediaBridge Self-Signed", Organization: []string{"MediaBridge"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dns,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(sanPath, []byte(sig), 0644); err != nil {
		return "", "", err
	}
	return certPath, keyPath, nil
}

// sanLists splits a user supplied comma/space separated list into DNS names
// and IP addresses, always including localhost loopback entries.
func sanLists(extra []string) (dns []string, ips []net.IP) {
	dnsSet := map[string]bool{"localhost": true}
	ipSet := map[string]bool{"127.0.0.1": true, "::1": true}
	for _, e := range extra {
		for _, v := range strings.FieldsFunc(strings.TrimSpace(e), func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == ';'
		}) {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			if i := strings.Index(v, "://"); i >= 0 {
				v = v[i+3:]
			}
			v = strings.SplitN(v, "/", 2)[0]
			v = strings.Trim(v, "[]")
			if v == "" {
				continue
			}
			if ip := net.ParseIP(v); ip != nil {
				ipSet[ip.String()] = true
			} else {
				dnsSet[strings.ToLower(v)] = true
			}
		}
	}
	for k := range dnsSet {
		dns = append(dns, k)
	}
	var ipStrs []string
	for k := range ipSet {
		ipStrs = append(ipStrs, k)
	}
	sort.Strings(dns)
	sort.Strings(ipStrs)
	for _, k := range ipStrs {
		ips = append(ips, net.ParseIP(k))
	}
	return dns, ips
}

// resolveCert resolves the actual cert/key file paths for a WebDAV TLS config;
// varDir is only used by the self-signed mode.
func resolveCert(c WebDAVConfig, varDir string) (certPath, keyPath string, err error) {
	if c.CertMode == "selfsigned" {
		return ensureSelfSigned(varDir, strings.Split(c.TLSDomains, ","))
	}
	if c.CertFile == "" || c.KeyFile == "" {
		return "", "", fmt.Errorf("自定义证书模式需要同时填写证书文件与密钥文件")
	}
	for _, p := range []string{c.CertFile, c.KeyFile} {
		if _, e := os.Stat(p); e != nil {
			return "", "", fmt.Errorf("证书文件不可访问 %s: %v", p, e)
		}
	}
	if _, e := tls.LoadX509KeyPair(c.CertFile, c.KeyFile); e != nil {
		return "", "", fmt.Errorf("证书/密钥不匹配或格式错误: %v", e)
	}
	return c.CertFile, c.KeyFile, nil
}

func selfSignedCertPEM(varDir string) string {
	b, err := os.ReadFile(filepath.Join(varDir, "certs", "selfsigned.crt"))
	if err != nil {
		return ""
	}
	return string(b)
}
