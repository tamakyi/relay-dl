package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var errBlockedTarget = errors.New("目标地址指向内网或保留地址，已拒绝")

var blockedPrefixes = func() []netip.Prefix {
	list := []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"255.255.255.255/32", "64:ff9b::/96", "100::/64", "2001:db8::/32",
	}
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func blockedAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() {
		return true
	}
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func safeControl(allowPrivate bool) func(network, address string, c syscall.RawConn) error {
	if allowPrivate {
		return nil
	}
	return func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return errBlockedTarget
		}
		if blockedAddr(ip) {
			return errBlockedTarget
		}
		return nil
	}
}

func hostMatch(host, pattern string) bool {
	pattern = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(pattern)), ".")
	if pattern == "" {
		return false
	}
	if strings.HasPrefix(pattern, "*.") {
		return strings.HasSuffix(host, pattern[1:])
	}
	return host == pattern
}

func hostAllowed(cfg config, host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, b := range cfg.blockHosts {
		if hostMatch(host, b) {
			return false
		}
	}
	if len(cfg.allowHosts) == 0 {
		return true
	}
	for _, a := range cfg.allowHosts {
		if hostMatch(host, a) {
			return true
		}
	}
	return false
}

func checkResolvesPublic(host string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("域名解析失败: %v", err)
	}
	if len(addrs) == 0 {
		return errors.New("域名没有解析结果")
	}
	for _, a := range addrs {
		ip, ok := netip.AddrFromSlice(a.IP)
		if !ok || blockedAddr(ip) {
			return errBlockedTarget
		}
	}
	return nil
}

func (s *server) validateTarget(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("缺少 url 参数")
	}
	if len(raw) > 4096 {
		return nil, errors.New("url 过长")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("url 格式不正确")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("只支持 http/https 链接")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, errors.New("url 缺少主机名")
	}
	if !hostAllowed(s.cfg, host) {
		return nil, errors.New("该域名不在允许范围内")
	}
	if !s.cfg.allowPrivate {
		if ip, err := netip.ParseAddr(host); err == nil && blockedAddr(ip) {
			return nil, errBlockedTarget
		}
		if s.cfg.proxy != nil {
			if err := checkResolvesPublic(host); err != nil {
				return nil, err
			}
		}
	}
	return u, nil
}

func newHTTPClient(cfg config) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if cfg.proxy == nil {
		dialer.Control = safeControl(cfg.allowPrivate)
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.headerTimeout,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
	}
	if cfg.proxy != nil {
		tr.Proxy = http.ProxyURL(cfg.proxy)
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("重定向次数过多")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("重定向到了不支持的协议")
			}
			host := strings.ToLower(req.URL.Hostname())
			if !hostAllowed(cfg, host) {
				return errors.New("重定向目标不在允许范围内")
			}
			if !cfg.allowPrivate {
				if ip, err := netip.ParseAddr(host); err == nil && blockedAddr(ip) {
					return errBlockedTarget
				}
				if cfg.proxy != nil {
					if err := checkResolvesPublic(host); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
}
