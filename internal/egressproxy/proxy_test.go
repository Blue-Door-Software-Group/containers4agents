package egressproxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAllowlist(t *testing.T) {
	a := Parse(" GitHub.com, *.npmjs.org ,,registry.example.com")
	for host, ok := range map[string]bool{
		"github.com": true, "GITHUB.COM.": true, "api.github.com": false,
		"registry.npmjs.org": true, "npmjs.org": false, "evilnpmjs.org": false,
		"registry.example.com": true, "example.com": false,
	} {
		if a.Allows(host) != ok {
			t.Errorf("%s: want %v", host, ok)
		}
	}
}

func TestPublicIP(t *testing.T) {
	for ip, ok := range map[string]bool{
		"140.82.112.3": true, "10.0.0.1": false, "172.18.0.24": false, "192.168.0.128": false, "169.254.169.254": false,
		"127.0.0.1": false, "100.64.1.1": false, "0.0.0.0": false, "::1": false, "fd00:ec2::254": false, "2606:4700::1111": true,
	} {
		if publicIP(net.ParseIP(ip)) != ok {
			t.Errorf("%s: want %v", ip, ok)
		}
	}
}

// fakeNet resolves allowed names to a public address and dials the test upstream instead.
func fakeNet(upstream string, addrs map[string]string) (func(context.Context, string) ([]net.IPAddr, error), func(context.Context, string, string) (net.Conn, error)) {
	lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		ip, ok := addrs[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, upstream)
	}
	return lookup, dial
}

func TestProxyLetsOnlyAllowedHostsThrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello from "+r.Host) }))
	defer upstream.Close()
	lookup, dial := fakeNet(strings.TrimPrefix(upstream.URL, "http://"), map[string]string{
		"github.com": "140.82.112.3", "evil.example": "140.82.112.4", "sneaky.github.com": "10.0.0.5",
	})
	p := &Proxy{Allow: Parse("github.com,*.github.com"), Lookup: lookup, Dial: dial}
	srv := httptest.NewServer(p)
	defer srv.Close()

	get := func(target string) (int, string) {
		req, _ := http.NewRequest("GET", target, nil)
		proxyURL, _ := http.NewRequest("GET", srv.URL, nil)
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL.URL)}}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("http://github.com/"); code != 200 || body != "hello from github.com" {
		t.Fatalf("allowed: %d %q", code, body)
	}
	if code, body := get("http://evil.example/"); code != 403 || !strings.Contains(body, "allowlist") {
		t.Fatalf("not allowed: %d %q", code, body)
	}
	if code, body := get("http://sneaky.github.com/"); code != 403 || !strings.Contains(body, "no public address") {
		t.Fatalf("allowed name resolving to a private address: %d %q", code, body)
	}
	if code, _ := get("http://github.com:8080/"); code != 403 {
		t.Fatalf("other ports: %d", code)
	}

	connect := func(target string) string {
		c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		line, _ := bufio.NewReader(c).ReadString('\n')
		return line
	}
	if line := connect("github.com:443"); !strings.Contains(line, "200") {
		t.Fatalf("CONNECT allowed: %q", line)
	}
	if line := connect("evil.example:443"); !strings.Contains(line, "403") {
		t.Fatalf("CONNECT not allowed: %q", line)
	}
	if line := connect("140.82.112.3:443"); !strings.Contains(line, "403") {
		t.Fatalf("CONNECT to a bare address: %q", line)
	}
}
