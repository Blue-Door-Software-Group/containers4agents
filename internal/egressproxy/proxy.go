// Package egressproxy is the forward proxy an egress_allowlist sandbox reaches the internet
// through: the sandbox sits on an internal network whose only other member is this proxy, which
// lets through only the hosts its allowlist names, on ports 80 and 443, and never to private
// addresses. It runs as `containers4agents egress-proxy` in its own container.
package egressproxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Allowlist matches hosts: "example.com" exactly, "*.example.com" any subdomain (not the apex).
type Allowlist []string

// Parse reads a comma-separated allowlist.
func Parse(s string) Allowlist {
	var out Allowlist
	for _, h := range strings.Split(s, ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

// Allows reports whether host (no port) may be reached.
func (a Allowlist) Allows(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, p := range a {
		if suffix, ok := strings.CutPrefix(p, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
		} else if host == p {
			return true
		}
	}
	return false
}

// publicIP: not loopback, private, link-local (metadata), CGNAT, multicast or unspecified.
func publicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64 {
		return false
	}
	return true
}

// Proxy is the forward proxy.
type Proxy struct {
	Allow Allowlist
	Log   *slog.Logger
	// Lookup and Dial default to the system resolver and a 15 s dialer (tests replace them).
	Lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
	Dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

// dialAllowed connects to host:port when host is allowed and resolves only to public addresses.
func (p *Proxy) dialAllowed(ctx context.Context, hostport string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, fmt.Errorf("bad address %q", hostport)
	}
	if port != "443" && port != "80" {
		return nil, fmt.Errorf("port %s isn't allowed (80 and 443 only)", port)
	}
	if !p.Allow.Allows(host) {
		return nil, fmt.Errorf("%s isn't on this sandbox's allowlist", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		return nil, fmt.Errorf("name a host, not an address")
	}
	lookup := p.Lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %v", host, err)
	}
	dial := p.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: 15 * time.Second}
		dial = d.DialContext
	}
	var last error = fmt.Errorf("%s has no public address", host)
	for _, ip := range ips {
		if !publicIP(ip.IP) {
			continue
		}
		c, err := dial(ctx, "tcp", net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if r.URL.Host == "" || r.URL.Scheme != "http" {
		http.Error(w, "egress proxy: send absolute http:// requests or CONNECT", http.StatusBadRequest)
		return
	}
	host := r.URL.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "80")
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return p.dialAllowed(ctx, host) }, Proxy: nil}
	defer tr.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.Header.Del("Proxy-Connection")
	out.Header.Del("Proxy-Authorization")
	resp, err := tr.RoundTrip(out)
	if err != nil {
		p.deny(w, r, err)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	up, err := p.dialAllowed(r.Context(), r.Host)
	if err != nil {
		p.deny(w, r, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "egress proxy: can't tunnel", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	go func() {
		if buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(up, buf, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(up, conn)
		up.Close()
	}()
	_, _ = io.Copy(conn, up)
	conn.Close()
}

func (p *Proxy) deny(w http.ResponseWriter, r *http.Request, err error) {
	if p.Log != nil {
		p.Log.Info("egress denied", "target", r.Host, "reason", err.Error())
	}
	http.Error(w, "egress proxy: "+err.Error(), http.StatusForbidden)
}

// Main runs the proxy: C4A_EGRESS_ALLOWLIST (comma-separated hosts) on :3128.
func Main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	p := &Proxy{Allow: Parse(os.Getenv("C4A_EGRESS_ALLOWLIST")), Log: log}
	log.Info("egress proxy listening", "addr", ":3128", "hosts", len(p.Allow))
	srv := &http.Server{Addr: ":3128", Handler: p, ReadHeaderTimeout: 15 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("egress proxy", "error", err.Error())
		os.Exit(1)
	}
}
