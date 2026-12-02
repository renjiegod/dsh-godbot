// Package agui connects to an owner's explicitly configured AG-UI agent.
package agui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var metadataHost = regexp.MustCompile(`(^|\.)metadata(\.google\.internal)?\.?$`)

// Keep loopback and private networks just behind the per-origin opt-in. Other
// special networks must stay unreachable even with that opt-in (ag-ui-stream.js).
var inaccessible = prefixes("0.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	"64:ff9b::/96", "64:ff9b:1::/48", "fe80::/10", "ff00::/8")
var sharedNAT = netip.MustParsePrefix("100.64.0.0/10")
var v4Compatible = netip.MustParsePrefix("::/96")

func prefixes(values ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(values))
	for i, value := range values {
		out[i] = netip.MustParsePrefix(value)
	}
	return out
}

func addressAllowed(addr netip.Addr, private bool) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" || addr.IsUnspecified() ||
		slices.ContainsFunc(inaccessible, func(p netip.Prefix) bool { return p.Contains(addr) }) ||
		(v4Compatible.Contains(addr) && !addr.IsLoopback()) {
		return false
	}
	return private || !(addr.IsLoopback() || addr.IsPrivate() || sharedNAT.Contains(addr))
}

// Endpoint is a URL assessed against the host's origin allowlist.
type Endpoint struct {
	url     *url.URL
	private bool
}

func (e Endpoint) String() string { return e.url.String() }
func (e Endpoint) Origin() string { return e.url.Scheme + "://" + e.url.Host }

// ParseEndpoint admits HTTPS or an explicitly allowed private HTTP origin.
// It does not make a request. DNS and IP restrictions also apply at connect time.
func ParseEndpoint(raw string, privateOrigins []string) (Endpoint, error) {
	invalid := errors.New("请输入 AG-UI 执行地址")
	if len(raw) > 1000 || raw == "" {
		return Endpoint{}, invalid
	}
	link, err := url.Parse(raw)
	if err != nil || link.Hostname() == "" || link.Opaque != "" {
		return Endpoint{}, invalid
	}
	scheme, host, port := strings.ToLower(link.Scheme), strings.ToLower(link.Hostname()), link.Port()
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return Endpoint{}, invalid
		}
		port = strconv.FormatUint(n, 10)
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	link.Scheme, link.Host = scheme, host
	if port != "" {
		link.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		link.Host = "[" + host + "]"
	}
	if link.Path == "" {
		link.Path = "/"
	}
	e := Endpoint{url: link}
	e.private = slices.Contains(privateOrigins, e.Origin())
	if (scheme != "https" && !e.private) || (scheme != "https" && scheme != "http") ||
		link.User != nil || link.ForceQuery || link.RawQuery != "" || strings.Contains(raw, "#") || metadataHost.MatchString(host) {
		return Endpoint{}, errors.New("远程 Agent 须使用 HTTPS 地址。内网 HTTP 须由管理员配置允许的来源，凭据请单独填写。")
	}
	if addr, err := netip.ParseAddr(host); err == nil && !addressAllowed(addr, e.private) {
		return Endpoint{}, errors.New("远程 Agent 地址不在允许的网络范围")
	}
	return e, nil
}

func (e Endpoint) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, addr := range addresses {
		if !addressAllowed(addr, e.private) {
			return nil, errors.New("远程 Agent 解析到禁止访问的网络")
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("远程 Agent 地址没有 DNS 解析结果")
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	for _, addr := range addresses {
		// Dial the exact IP just evaluated. The TLS hostname is still the URL's
		// hostname, since the HTTP transport owns TLS.
		var conn net.Conn
		conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

// Open starts a single request to the configured agent. A connection cannot be
// followed to a different origin or use the environment's outbound proxies.
func (e Endpoint) Open(ctx context.Context, input Input, token string) (*Events, error) {
	payload, err := json.Marshal(struct {
		Input
		State          map[string]any `json:"state"`
		Tools          []any          `json:"tools"`
		Context        []any          `json:"context"`
		ForwardedProps map[string]any `json:"forwardedProps"`
	}{input, map[string]any{}, []any{}, []any{}, map[string]any{}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: e.dial, DisableKeepAlives: true, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode < 200 || response.StatusCode >= 300 || kind != "text/event-stream" {
		response.Body.Close()
		return nil, fmt.Errorf("远程 Agent 须返回 AG-UI 事件流，HTTP %d", response.StatusCode)
	}
	return newEvents(response.Body, input.ThreadID, input.RunID), nil
}
