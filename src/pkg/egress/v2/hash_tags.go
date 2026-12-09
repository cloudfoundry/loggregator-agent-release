package v2

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

func HashTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}

	elements := make([]mapElement, 0, len(tags))
	for k, v := range tags {
		elements = append(elements, mapElement{k, v})
	}
	if len(elements) > 1 {
		slices.SortFunc(elements, func(a, b mapElement) int { return cmp.Compare(a.k, b.k) })
	}

	var (
		result strings.Builder
		// hexDigest holds the 64-character hex encoding of a SHA-256 digest. It
		// is reused for every string and copied into result.
		hexDigest [sha256.Size * 2]byte
	)
	// Each tag contributes two hex digests: one for the key, one for the value.
	result.Grow(len(elements) * 2 * len(hexDigest))

	// appendHexSHA256 appends the hex-encoded SHA-256 of s to result.
	appendHexSHA256 := func(s string) {
		rawDigest := sha256.Sum256([]byte(s))
		hex.Encode(hexDigest[:], rawDigest[:])
		result.Write(hexDigest[:])
	}
	for _, element := range elements {
		appendHexSHA256(element.k)
		appendHexSHA256(element.v)
	}
	return result.String()
}

type mapElement struct {
	k, v string
}
