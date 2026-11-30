package hashutil

import (
	"crypto/sha256"
	"encoding/hex"
	"hash/fnv"
)

// SHA256Hex returns the full lowercase hex SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ShortID returns a deterministic 12-character hex prefix for content addressing.
func ShortID(input string) string {
	return SHA256Hex([]byte(input))[:12]
}

// FNV64a computes a 64-bit FNV-1a checksum.
func FNV64a(input string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(input))
	return h.Sum64()
}
