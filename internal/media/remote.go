package media

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	ImageMaxBytes     = 20 << 20
	ImageFetchTimeout = 30 * time.Second
	MaxRedirects      = 5
)

// RemoteFetchClientOverride lets tests inject an HTTP client without bypassing SSRF tests.
var RemoteFetchClientOverride *http.Client

func IsDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Carrier-grade NAT (100.64.0.0/10) and documentation/benchmark ranges.
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if (ip4[0] == 192 && ip4[1] == 0 && (ip4[2] == 0 || ip4[2] == 2)) ||
			(ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19 || (ip4[1] == 51 && ip4[2] == 100))) ||
			(ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113) {
			return true
		}
	}
	return false
}

func ValidateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid attachment URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported attachment URL scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("attachment URLs with embedded credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("attachment URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("attachment URL host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil && IsDisallowedIP(ip) {
		return nil, fmt.Errorf("attachment URL IP %s is not allowed", ip)
	}
	return u, nil
}

func NewSSRFSafeHTTPClient() *http.Client {
	if RemoteFetchClientOverride != nil {
		return RemoteFetchClientOverride
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIPs []net.IPAddr
			for _, ipAddr := range ips {
				if IsDisallowedIP(ipAddr.IP) {
					return nil, fmt.Errorf("refusing connection to non-public IP %s", ipAddr.IP)
				}
				safeIPs = append(safeIPs, ipAddr)
			}
			if len(safeIPs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			var lastErr error
			for _, ipAddr := range safeIPs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= MaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			// Never forward signed query URLs across cross-origin redirects.
			req.Header.Del("Referer")
			_, err := ValidateRemoteURL(req.URL.String())
			return err
		},
	}
}

func FetchRemoteAttachment(rawURL string, maxBytes int64) ([]byte, string, error) {
	return FetchRemoteAttachmentContext(context.Background(), rawURL, maxBytes)
}

func FetchRemoteAttachmentContext(parent context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	if _, err := ValidateRemoteURL(rawURL); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(parent, ImageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	client := NewSSRFSafeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetching attachment: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", fmt.Errorf("attachment larger than %d bytes", maxBytes)
	}
	mimeType := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return raw, mimeType, nil
}
