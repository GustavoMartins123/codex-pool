package clientip

import (
	"net"
	"os"
	"strings"
)

// defaultCloudflareCIDRs are Cloudflare's published edge ranges
// (https://www.cloudflare.com/ips/). CF-Connecting-IP is only meaningful when
// the hop that reached our trusted proxies is one of these edges; anyone else
// can send the header with any value.
var defaultCloudflareCIDRs = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

// CloudflareEnv overrides the edge ranges: a comma-separated CIDR list, or
// "none" to never honour CF-Connecting-IP.
const CloudflareEnv = "PROXY_CLOUDFLARE_CIDRS"

// CloudflareNetsFromEnv returns the configured Cloudflare edge ranges.
func CloudflareNetsFromEnv() ([]*net.IPNet, error) {
	raw, set := os.LookupEnv(CloudflareEnv)
	raw = strings.TrimSpace(raw)
	if !set || raw == "" {
		return ParseNetList(CloudflareEnv, defaultCloudflareCIDRs)
	}
	if strings.EqualFold(raw, "none") {
		return nil, nil
	}
	return ParseNetList(CloudflareEnv, splitCommaEntries(raw))
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
