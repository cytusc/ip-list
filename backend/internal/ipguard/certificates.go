package ipguard

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"

	"ipguard/backend/internal/probebind"
)

const certificateAttempts = 3

type certificateCheck struct {
	Fingerprint string     `json:"sha256,omitempty"`
	Status      string     `json:"status"`
	ServerName  string     `json:"server_name"`
	Subject     string     `json:"subject,omitempty"`
	Issuer      string     `json:"issuer,omitempty"`
	DNSNames    []string   `json:"dns_names,omitempty"`
	NotAfter    *time.Time `json:"not_after,omitempty"`
	CheckedAt   time.Time  `json:"checked_at"`
	Attempts    int        `json:"attempts"`
	Error       string     `json:"error,omitempty"`
}

// Each attempt opens a new direct connection to the candidate IP, retaining the
// node's original SNI. Session resumption is disabled so every attempt checks a
// fresh certificate chain. The scan's per-IP deadline bounds all three attempts.
func checkCertificate(ctx context.Context, template map[string]any, ip netip.Addr) (*certificateCheck, error) {
	return checkCertificateWithRoots(ctx, template, ip, nil)
}

func checkCertificateWithRoots(ctx context.Context, template map[string]any, ip netip.Addr, roots *x509.CertPool) (*certificateCheck, error) {
	result := &certificateCheck{Status: "error", CheckedAt: time.Now().UTC()}
	result.ServerName, _ = template["servername"].(string)
	if template["tls"] != true {
		result.Status = "not_required"
		return result, nil
	}
	if result.ServerName == "" {
		result.Status = "invalid"
		result.Error = "TLS 节点未配置 SNI，无法验证入口证书"
		return result, errors.New(result.Error)
	}
	port, err := strconv.Atoi(fmt.Sprint(template["port"]))
	if err != nil || port < 1 || port > 65535 {
		return result, errors.New("无效的 TLS 端口")
	}
	dialer := &net.Dialer{}
	if iface := env("PROBE_INTERFACE", ""); iface != "" {
		device, err := net.InterfaceByName(iface)
		if err != nil {
			result.Error = "Configured TLS probe interface was not found"
			return result, errors.New(result.Error)
		}
		dialer.Control = func(_, _ string, raw syscall.RawConn) error { return probebind.Socket(raw, *device) }
	}
	alpn := []string(nil)
	switch value := template["alpn"].(type) {
	case []string:
		alpn = value
	case []any:
		for _, v := range value {
			if s, ok := v.(string); ok {
				alpn = append(alpn, s)
			}
		}
	}
	config := &tls.Config{ServerName: result.ServerName, RootCAs: roots, NextProtos: alpn, MinVersion: tls.VersionTLS12}
	address := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	var lastCert *x509.Certificate
	for i := 0; i < certificateAttempts; i++ {
		result.Attempts++
		raw, err := dialer.DialContext(ctx, "tcp4", address)
		if err != nil {
			result.Error = "入口 TLS 连接失败或超时"
			return result, err
		}
		conn := tls.Client(raw, config)
		err = conn.HandshakeContext(ctx)
		state := conn.ConnectionState()
		_ = conn.Close()
		certs := state.PeerCertificates
		var verifyError *tls.CertificateVerificationError
		if errors.As(err, &verifyError) {
			certs = verifyError.UnverifiedCertificates
		}
		if len(certs) > 0 && !certs[0].Equal(lastCert) {
			cert := certs[0]
			lastCert = cert
			result.Fingerprint = fmt.Sprintf("%x", sha256.Sum256(cert.Raw))
			result.Subject = cert.Subject.String()
			result.Issuer = cert.Issuer.String()
			result.DNSNames = cert.DNSNames
			result.NotAfter = &cert.NotAfter
		}
		if err != nil {
			if verifyError != nil {
				result.Status = "invalid"
				result.Error = fmt.Sprintf("入口证书验证失败（SNI %s）：%v", result.ServerName, verifyError.Err)
			} else {
				result.Error = "入口 TLS 握手失败或超时"
			}
			return result, err
		}
	}
	result.Status = "passed"
	result.CheckedAt = time.Now().UTC()
	return result, nil
}

func (a *app) certificateIssues(w http.ResponseWriter, r *http.Request) {
	p, ok := a.listPage(w, r, 50, `WITH active AS MATERIALIZED (
 SELECT DISTINCT md5(share_uri) AS config_hash FROM nodes WHERE enabled AND share_uri<>''
 ) SELECT count(*) FROM node_ip_pool p JOIN active n ON n.config_hash=p.config_hash
 WHERE family(p.ip)=4 AND p.certificate->>'status'='invalid'
 `)
	if !ok {
		return
	}
	// Locate the page using only indexed columns before fetching certificate
	// JSON. Deep pages must not read every preceding certificate from the heap.
	rows, err := a.db.Query(r.Context(), `WITH active AS MATERIALIZED (
 SELECT DISTINCT ON (md5(share_uri)) md5(share_uri) AS config_hash,id,name FROM nodes
 WHERE enabled AND share_uri<>'' ORDER BY md5(share_uri),id
 ), selected AS MATERIALIZED (
 SELECT p.checked_at,p.ip,p.protocol,p.config_hash FROM node_ip_pool p
 WHERE family(p.ip)=4 AND p.certificate->>'status'='invalid' AND p.config_hash=ANY(ARRAY(SELECT config_hash FROM active))
 ORDER BY p.checked_at DESC,p.ip,p.protocol LIMIT $1 OFFSET $2
 ) SELECT host(p.ip),p.protocol,n.id::text,n.name,p.certificate,p.checked_at
 FROM selected s JOIN node_ip_pool p ON p.protocol=s.protocol AND p.ip=s.ip
 JOIN active n ON n.config_hash=s.config_hash ORDER BY s.checked_at DESC,s.ip,s.protocol`, p.Size, p.Offset())
	if err != nil {
		dbError(w, err)
		return
	}
	defer rows.Close()
	type issue struct {
		IP          string          `json:"ip"`
		Protocol    string          `json:"protocol"`
		NodeID      string          `json:"node_id"`
		NodeName    string          `json:"node_name"`
		Certificate json.RawMessage `json:"certificate"`
		CheckedAt   time.Time       `json:"checked_at"`
	}
	items := []issue{}
	for rows.Next() {
		var item issue
		if err = rows.Scan(&item.IP, &item.Protocol, &item.NodeID, &item.NodeName, &item.Certificate, &item.CheckedAt); err != nil {
			dbError(w, err)
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		dbError(w, err)
		return
	}
	respond(w, 200, items)
}
