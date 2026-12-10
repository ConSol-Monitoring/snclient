package snclient

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// allowedHostsCacheTTL is how long resolved names are cached.
const allowedHostsCacheTTL = time.Hour

type AllowedHostConfig struct {
	Allowed  []AllowedHost
	UseCache bool
}

func NewAllowedHostConfig(conf *ConfigSection) (*AllowedHostConfig, error) {
	ahc := &AllowedHostConfig{}

	// parse / set allowed hosts
	allowed, _ := conf.GetStringList("allowed hosts")
	for _, allow := range allowed {
		ahc.Allowed = append(ahc.Allowed, NewAllowedHost(allow))
	}

	// parse / set cache allowed hosts
	cacheAllowedHosts, ok := conf.GetBool("cache allowed hosts")
	if ok {
		ahc.UseCache = cacheAllowedHosts
	} else {
		ahc.UseCache = true
	}

	ahc.Debug()

	return ahc, nil
}

// Checks if remoteAddr is in allowed hosts
// Accepts both IPv4 and IPv6
func (ahc *AllowedHostConfig) Check(ctx context.Context, remoteAddr string) bool {
	if len(ahc.Allowed) == 0 {
		return true
	}

	addressCopy := remoteAddr

	idx := strings.LastIndex(remoteAddr, ":")
	if idx != -1 {
		remoteAddr = remoteAddr[:idx]
	}

	if strings.HasPrefix(remoteAddr, "[") && strings.HasSuffix(remoteAddr, "]") {
		remoteAddr = strings.TrimPrefix(remoteAddr, "[")
		remoteAddr = strings.TrimSuffix(remoteAddr, "]")
	}

	addr, err := netip.ParseAddr(remoteAddr)
	if err != nil {
		log.Warnf("cannot parse remote address: %s: %s", addressCopy, err.Error())

		return false
	}

	for i := range ahc.Allowed {
		if ahc.Allowed[i].Contains(ctx, addr, ahc.UseCache) {
			return true
		}
	}

	return false
}

func (ahc *AllowedHostConfig) Debug() {
	if len(ahc.Allowed) == 0 {
		log.Debugf("allowed hosts: all")
	} else {
		log.Debugf("allowed hosts:")
		for _, allow := range ahc.Allowed {
			log.Debugf("    - %s", allow.String())
		}
	}
}

// Represents an item in the allowed hosts list, can be an hostname, IP or IP prefix
type AllowedHost struct {
	Prefix            *netip.Prefix
	IP                *netip.Addr
	HostName          *string
	ResolveCacheMutex *sync.RWMutex
	ResolveCache      []netip.Addr
	ResolveCacheTime  time.Time
}

func NewAllowedHost(name string) AllowedHost {
	allowed := AllowedHost{}

	if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
		name = strings.TrimPrefix(name, "[")
		name = strings.TrimSuffix(name, "]")
	}

	// is it a netrange?
	netRange, err := netip.ParsePrefix(name)
	if err == nil {
		allowed.Prefix = &netRange

		return allowed
	}

	// is it an ip address ipv4/ipv6
	if ip, err := netip.ParseAddr(name); err == nil {
		allowed.IP = &ip

		return allowed
	}

	allowed.HostName = &name
	allowed.ResolveCacheMutex = &sync.RWMutex{}

	return allowed
}

func (a *AllowedHost) String() string {
	switch {
	case a.Prefix != nil:
		return a.Prefix.String()
	case a.IP != nil:
		return a.IP.String()
	case a.HostName != nil:
		return *a.HostName
	}

	return ""
}

func (a *AllowedHost) Contains(ctx context.Context, addr netip.Addr, useCaching bool) bool {
	switch {
	case a.Prefix != nil:
		return a.Prefix.Contains(addr)
	case a.IP != nil:
		return a.IP.Compare(addr) == 0
	case a.HostName != nil:
		var resolved []netip.Addr

		a.ResolveCacheMutex.RLock()
		if !useCaching || len(a.ResolveCache) == 0 || a.ResolveCacheTime.IsZero() || time.Since(a.ResolveCacheTime) > allowedHostsCacheTTL {
			a.ResolveCacheMutex.RUnlock()
			resolved = a.resolveCache(ctx)

			if useCaching {
				a.ResolveCacheMutex.Lock()
				a.ResolveCache = resolved
				a.ResolveCacheTime = time.Now()
				a.ResolveCacheMutex.Unlock()
			}
		} else {
			resolved = a.ResolveCache
			a.ResolveCacheMutex.RUnlock()
		}

		for _, i := range resolved {
			if i.Compare(addr) == 0 {
				return true
			}
		}

		return false
	}

	return false
}

func (a *AllowedHost) resolveCache(ctx context.Context) []netip.Addr {
	resolved := make([]netip.Addr, 0)

	ips, err := net.DefaultResolver.LookupIPAddr(ctx, *a.HostName)
	if err != nil {
		log.Debugf("dns lookup for %s failed: %s", *a.HostName, err.Error())

		return resolved
	}

	for _, v := range ips {
		i, err := netip.ParseAddr(v.String())
		if err == nil {
			resolved = append(resolved, i)
		}
	}

	return resolved
}
