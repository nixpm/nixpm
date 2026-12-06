package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

var (
	wsLocksMu sync.Mutex
	wsLocks   = map[string]*sync.Mutex{}
)

// lockWSCacheEntry serializes concurrent builds of the exact same content-hashed
// workspace artifact when running `nixpm build -j N` across multiple apps.
func lockWSCacheEntry(key string) func() {
	wsLocksMu.Lock()
	mu, ok := wsLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		wsLocks[key] = mu
	}
	wsLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// computeWorkspaceFingerprint returns a deterministic 16-hex-char content hash over
// all source files in srcDir (ignoring build outputs/caches) plus caller-supplied
// config & upstream dependency fingerprints.
func computeWorkspaceFingerprint(srcDir string, extraInputs ...string) (string, error) {
	h := sha256.New()
	for _, ex := range extraInputs {
		_, _ = io.WriteString(h, "extra:")
		_, _ = io.WriteString(h, ex)
		_, _ = io.WriteString(h, "\n")
	}

	var relFiles []string
	err := filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			// Skip dangling symlinks or unreadable build artifacts rather than aborting fingerprinting
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		base := filepath.Base(path)
		if info.IsDir() {
			switch base {
			case ".git", "node_modules", ".nixpm", "vendor", "dist", "bin", "target":
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode().IsRegular() {
			relFiles = append(relFiles, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(relFiles)

	for _, rel := range relFiles {
		_, _ = io.WriteString(h, "file:")
		_, _ = io.WriteString(h, filepath.ToSlash(rel))
		_, _ = io.WriteString(h, "\x00")
		f, err := os.Open(filepath.Join(srcDir, rel))
		if err != nil {
			return "", err
		}
		_, cpErr := io.Copy(h, f)
		_ = f.Close()
		if cpErr != nil {
			return "", cpErr
		}
		_, _ = io.WriteString(h, "\n")
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

func hashFileBytes(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

func hashNodeModulesLinks(nmDir string) string {
	h := sha256.New()
	var items []string
	_ = filepath.Walk(nmDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(nmDir, path)
		if err != nil || rel == "." {
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(path)
			items = append(items, filepath.ToSlash(rel)+"->"+target)
			return filepath.SkipDir
		}
		return nil
	})
	sort.Strings(items)
	for _, item := range items {
		_, _ = io.WriteString(h, item+"\n")
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func safeCacheKey(s string) string {
	return strings.NewReplacer("/", "__", "@", "_", ":", "_", " ", "_").Replace(s)
}

func wsCacheEntryDir(projectDir, eco, name, fingerprint string) string {
	base := strings.TrimSpace(os.Getenv("NIXPM_BUILD_CACHE_DIR"))
	if base == "" {
		if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
			base = filepath.Join(xdg, "nixpm", "build")
		} else if home := os.Getenv("HOME"); home != "" {
			base = filepath.Join(home, ".cache", "nixpm", "build")
		} else {
			base = filepath.Join(projectDir, ".nixpm", "ws-cache")
		}
	}
	return filepath.Join(base, eco, fmt.Sprintf("%s-%s", safeCacheKey(name), fingerprint))
}
