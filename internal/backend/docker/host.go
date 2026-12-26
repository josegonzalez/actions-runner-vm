package docker

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// IsRemote reports whether the remote setting of a backend is certainly the address
// of another machine than this one, which has the given name and addresses. Without
// the setting, the tool decides where containers run.
func IsRemote(remote, hostname string, addrs []netip.Addr) bool {
	u, err := url.Parse(remote)
	if err != nil || !slices.Contains([]string{"ssh", "tcp", "http", "https"}, u.Scheme) {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if name == "" {
		return false
	}
	if addr, err := netip.ParseAddr(name); err == nil {
		addr = addr.Unmap().WithZone("")
		return !addr.IsLoopback() && !addr.IsUnspecified() && !slices.Contains(addrs, addr)
	}
	// Tools and the resolver read numbers such as 127.1 or 0x7f000001 as addresses
	if last := name[strings.LastIndex(name, ".")+1:]; last[0] >= '0' && last[0] <= '9' {
		return false
	}
	// Orbstack's machines run on this Mac, and have these names
	for _, local := range []string{"localhost", "orb", "orb.local", "docker.internal"} {
		if name == local || strings.HasSuffix(name, "."+local) {
			return false
		}
	}
	first := func(name string) string {
		name, _, _ = strings.Cut(name, ".")
		return name
	}
	return hostname != "" && first(name) != first(strings.ToLower(hostname))
}
