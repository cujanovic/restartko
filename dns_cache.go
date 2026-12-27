package main

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

var errUnusableAddress = errors.New("no usable destination IP address")

// DNSCacheEntry holds cached DNS resolution with expiry
type DNSCacheEntry struct {
	ResolvedIP  string
	OriginalDNS string
	CachedAt    time.Time
	ExpiresAt   time.Time
}

// DNSCache manages DNS resolution caching
type DNSCache struct {
	entries map[string]*DNSCacheEntry // key: hostname
	ttl     time.Duration
	lookup  func(context.Context, string, string) ([]net.IP, error)
	mu      sync.RWMutex
}

// NewDNSCache creates a new DNS cache with specified TTL
func NewDNSCache(ttl time.Duration) *DNSCache {
	if ttl == 0 {
		ttl = 5 * time.Minute // Default: 5 minutes
	}
	return &DNSCache{
		entries: make(map[string]*DNSCacheEntry),
		ttl:     ttl,
		lookup:  net.DefaultResolver.LookupIP,
	}
}

// Resolve resolves a hostname to IP, using cache if available and valid
// Returns the resolved IP, whether IP changed, and any error
func (dc *DNSCache) Resolve(address string) (string, bool, error) {
	return dc.resolve(context.Background(), address)
}

func (dc *DNSCache) resolve(ctx context.Context, address string) (string, bool, error) {
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	// Check if it's already an IP address
	if ip := net.ParseIP(address); ip != nil {
		if ip.IsUnspecified() {
			return "", false, errUnusableAddress
		}
		// It's an IP, no DNS needed
		return address, false, nil
	}

	dc.mu.RLock()
	previous := dc.entries[address]
	if previous != nil && time.Now().Before(previous.ExpiresAt) {
		dc.mu.RUnlock()
		return previous.ResolvedIP, false, nil
	}
	dc.mu.RUnlock()

	ips, err := dc.lookup(ctx, "ip", address)
	if ctxErr := ctx.Err(); ctxErr != nil {
		if ctxErr == context.Canceled {
			return "", false, ctxErr
		}
		err = ctxErr
	}
	if err == nil && len(ips) == 0 {
		err = &net.DNSError{Err: "no IP addresses found", Name: address, IsNotFound: true}
	}
	var resolvedIP string
	if err == nil {
		// An unspecified destination can reach the local machine. Prefer a
		// usable IPv4 answer, keeping the first usable IPv6 as a fallback.
		for _, ip := range ips {
			if ip.To16() == nil || ip.IsUnspecified() {
				continue
			}
			if ip.To4() != nil {
				resolvedIP = ip.String()
				break
			}
			if resolvedIP == "" {
				resolvedIP = ip.String()
			}
		}
		if resolvedIP == "" {
			err = errUnusableAddress
		}
	}
	if err != nil {
		if cached := dc.GetCachedIP(address); cached != "" {
			LogWarn("DNS lookup failed for %s, using cached IP %s: %v", address, cached, err)
			return cached, false, nil
		}
		return "", false, err
	}

	// Another monitor may have refreshed this entry while the lookup ran.
	// An older response must not overwrite a newer successful refresh.
	now := time.Now()
	dc.mu.Lock()
	if current := dc.entries[address]; current != nil && current != previous && now.Before(current.ExpiresAt) {
		dc.mu.Unlock()
		return current.ResolvedIP, false, nil
	}
	ipChanged := previous != nil && previous.ResolvedIP != resolvedIP
	dc.entries[address] = &DNSCacheEntry{
		ResolvedIP:  resolvedIP,
		OriginalDNS: address,
		CachedAt:    now,
		ExpiresAt:   now.Add(dc.ttl),
	}
	dc.mu.Unlock()

	if ipChanged {
		LogInfo("DNS IP changed for %s: %s → %s", address, previous.ResolvedIP, resolvedIP)
	}
	LogDebug("📝 DNS cached: %s → %s (TTL: %v)", address, resolvedIP, dc.ttl)

	return resolvedIP, ipChanged, nil
}

// GetCachedIP returns the cached IP without resolving, or empty string if not cached
func (dc *DNSCache) GetCachedIP(address string) string {
	dc.mu.RLock()
	defer dc.mu.RUnlock()

	if entry, exists := dc.entries[address]; exists {
		return entry.ResolvedIP
	}
	return ""
}

// InvalidateCache forces a cache entry to be re-resolved on next lookup
func (dc *DNSCache) InvalidateCache(address string) {
	dc.mu.Lock()
	defer dc.mu.Unlock()

	if entry, exists := dc.entries[address]; exists {
		entry.ExpiresAt = time.Now().Add(-1 * time.Minute) // Expire it
		LogDebug("🗑️  DNS cache invalidated for %s", address)
	}
}

// CleanupExpired removes expired cache entries (call periodically)
func (dc *DNSCache) CleanupExpired() {
	dc.mu.Lock()
	defer dc.mu.Unlock()

	now := time.Now()
	removed := 0

	for addr, entry := range dc.entries {
		if now.After(entry.ExpiresAt) {
			delete(dc.entries, addr)
			removed++
		}
	}

	if removed > 0 {
		LogDebug("🧹 Cleaned up %d expired DNS cache entries", removed)
	}
}

// GetCacheStats returns cache statistics
func (dc *DNSCache) GetCacheStats() map[string]interface{} {
	dc.mu.RLock()
	defer dc.mu.RUnlock()

	stats := make(map[string]interface{})
	stats["total_entries"] = len(dc.entries)
	stats["ttl_minutes"] = dc.ttl.Minutes()

	entries := make([]map[string]interface{}, 0)
	now := time.Now()

	for _, entry := range dc.entries {
		entryInfo := map[string]interface{}{
			"hostname":       entry.OriginalDNS,
			"ip":             entry.ResolvedIP,
			"cached_at":      entry.CachedAt.Format("2006-01-02 15:04:05"),
			"expires_in_sec": int(entry.ExpiresAt.Sub(now).Seconds()),
		}
		entries = append(entries, entryInfo)
	}

	stats["entries"] = entries
	return stats
}
