package agentdispatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// capabilityCacheMaxAge bounds how long a cached provider version is reused.
// The binary fingerprint cannot see launchers (such as Muse's) that update and
// run a separate binary without changing themselves, so entries also expire.
const capabilityCacheMaxAge = time.Hour

type capabilityCache struct {
	Entries map[string]capabilityCacheEntry `json:"entries"`
}

type capabilityCacheEntry struct {
	Identity  string    `json:"identity"`
	Version   string    `json:"version"`
	CheckedAt time.Time `json:"checked_at"`
}

// compatibleTargetVersionCached resolves a supported provider version, reusing
// matching cache entries only while their check time is less than one hour old.
// Missing or future check times force a fresh probe; an injected lookup bypasses
// the cache.
func compatibleTargetVersionCached(root string, path string, target targetMeta, lookup func(string, string) (string, error)) (targetMeta, string, error) {
	return compatibleTargetVersionCachedWith(root, target.Name, path, target, lookup, nil)
}

func compatibleTargetVersionCachedWith(
	root string,
	cacheKey string,
	path string,
	target targetMeta,
	overrideLookup func(string, string) (string, error),
	probe func(string, string) (string, error),
) (targetMeta, string, error) {
	if overrideLookup != nil {
		return compatibleTargetVersion(path, target, overrideLookup)
	}
	identity, err := providerBinaryIdentity(path, target.Name)
	if err != nil {
		return targetMeta{}, "", wrapExitError(ExitUnavailable, fmt.Sprintf("identify %s binary", target.Name), err)
	}
	var version string
	err = withCapabilityCacheLock(root, func() error {
		cache := capabilityCache{Entries: map[string]capabilityCacheEntry{}}
		cachePath := capabilityCachePath(root)
		if readErr := readJSON(cachePath, &cache); readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			return wrapExitError(ExitConfig, "read dispatch capability cache", readErr)
		}
		if cache.Entries == nil {
			cache.Entries = map[string]capabilityCacheEntry{}
		}
		now := time.Now().UTC()
		if entry, ok := cache.Entries[cacheKey]; ok && entry.Identity == identity {
			if age := now.Sub(entry.CheckedAt); age >= 0 && age < capabilityCacheMaxAge {
				version = entry.Version
				return nil
			}
		}
		resolved, resolveErr := requireSupportedVersion(path, target.Name, probe)
		if resolveErr != nil {
			return resolveErr
		}
		version = resolved
		cache.Entries[cacheKey] = capabilityCacheEntry{Identity: identity, Version: resolved, CheckedAt: now}
		if err := writeJSONAtomic(cachePath, cache); err != nil {
			return wrapExitError(ExitConfig, "publish dispatch capability cache", err)
		}
		return nil
	})
	if err != nil {
		return targetMeta{}, "", err
	}
	target.Binary = path
	return target, version, nil
}

func providerBinaryIdentity(path string, agent string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, _ := info.Sys().(*syscall.Stat_t)
	device, inode := any(0), any(0)
	if stat != nil {
		device, inode = stat.Dev, stat.Ino
	}
	return fmt.Sprintf("%s|%d|%d|%d|%d|%s", path, device, inode, info.Size(), info.ModTime().UnixNano(), supportedProviderVersions[agent]), nil
}

func capabilityCachePath(root string) string {
	return filepath.Join(root, ".agent-layer", "state", "dispatch-capabilities", "cache.json")
}

func withCapabilityCacheLock(root string, fn func() error) error {
	path := filepath.Join(root, ".agent-layer", "state", "dispatch-capabilities", "cache.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- fixed Agent Layer state path.
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil { //nolint:gosec // supported Unix descriptor.
		return err
	}
	defer func() { _ = unix.Flock(int(file.Fd()), unix.LOCK_UN) }() //nolint:gosec // supported Unix descriptor.
	return fn()
}
