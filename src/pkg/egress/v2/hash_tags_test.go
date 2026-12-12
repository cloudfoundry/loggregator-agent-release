package v2_test

import (
	"fmt"
	"regexp"
	"testing"

	v2 "code.cloudfoundry.org/loggregator-agent-release/src/pkg/egress/v2"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// hexDigestLen is the length of one hex-encoded SHA-256 digest. HashTags emits
// two per tag: one for the key and one for the value.
const hexDigestLen = 64

var _ = Describe("HashTags", func() {
	It("returns an empty string for an empty map", func() {
		Expect(v2.HashTags(map[string]string{})).To(BeEmpty())
	})

	It("returns an empty string for a nil map", func() {
		Expect(v2.HashTags(nil)).To(BeEmpty())
	})

	It("returns a non-empty hex string for a single tag", func() {
		hash := v2.HashTags(map[string]string{"key": "value"})

		Expect(hash).To(HaveLen(2 * hexDigestLen))
		Expect(hash).To(MatchRegexp(`^[0-9a-f]+$`))
	})

	It("emits two digests per tag", func() {
		for _, n := range []int{1, 2, 5, 50} {
			tags := make(map[string]string, n)
			for i := 0; i < n; i++ {
				tags[fmt.Sprintf("key-%d", i)] = fmt.Sprintf("value-%d", i)
			}

			Expect(v2.HashTags(tags)).To(HaveLen(n * 2 * hexDigestLen))
		}
	})

	// The expected values below were computed independently with
	// `printf %s <string> | sha256sum`. They pin the exact output format, which
	// callers may rely on as a stable grouping key across agent versions.
	Describe("exact digest values", func() {
		const (
			sha256Key   = "2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683"
			sha256Value = "cd42404d52ad55ccfa9aca4adc828aa5800ad9d385a0671fbcbf724118320619"
			sha256A     = "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"
			sha256One   = "6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f1d49c01e52ddb7875b4b"
			sha256B     = "3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d"
			sha256Two   = "d4735e3a265e16eee03f59718b9b5d03019c07d8b6c51f90da3a666eec13ab35"
			sha256Empty = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		)

		It("hashes a single tag as sha256(key) followed by sha256(value)", func() {
			Expect(v2.HashTags(map[string]string{"key": "value"})).
				To(Equal(sha256Key + sha256Value))
		})

		It("hashes multiple tags in key order", func() {
			Expect(v2.HashTags(map[string]string{"b": "2", "a": "1"})).
				To(Equal(sha256A + sha256One + sha256B + sha256Two))
		})

		It("hashes empty keys and values as the sha256 of the empty string", func() {
			Expect(v2.HashTags(map[string]string{"": ""})).
				To(Equal(sha256Empty + sha256Empty))
		})
	})

	It("is deterministic", func() {
		tags := map[string]string{"a": "1", "b": "2", "c": "3"}

		Expect(v2.HashTags(tags)).To(Equal(v2.HashTags(tags)))
	})

	It("returns the same hash for equal maps built in different orders", func() {
		first := map[string]string{}
		second := map[string]string{}
		keys := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		for i, k := range keys {
			first[k] = fmt.Sprint(i)
			second[keys[len(keys)-1-i]] = fmt.Sprint(len(keys) - 1 - i)
		}

		// Repeat to give Go's randomized map iteration a chance to misbehave.
		for i := 0; i < 50; i++ {
			Expect(v2.HashTags(first)).To(Equal(v2.HashTags(second)))
		}
	})

	It("orders digests by key", func() {
		hash := v2.HashTags(map[string]string{"b": "2", "a": "1"})

		Expect(hash).To(Equal(
			v2.HashTags(map[string]string{"a": "1"}) +
				v2.HashTags(map[string]string{"b": "2"}),
		))
	})

	It("returns different hashes for different values", func() {
		Expect(v2.HashTags(map[string]string{"a": "1"})).
			NotTo(Equal(v2.HashTags(map[string]string{"a": "2"})))
	})

	It("returns different hashes for different keys", func() {
		Expect(v2.HashTags(map[string]string{"a": "1"})).
			NotTo(Equal(v2.HashTags(map[string]string{"b": "1"})))
	})

	It("distinguishes a swapped key and value", func() {
		Expect(v2.HashTags(map[string]string{"a": "b"})).
			NotTo(Equal(v2.HashTags(map[string]string{"b": "a"})))
	})

	It("does not confuse the boundary between key and value", func() {
		Expect(v2.HashTags(map[string]string{"ab": "c"})).
			NotTo(Equal(v2.HashTags(map[string]string{"a": "bc"})))
	})

	It("hashes empty keys and values", func() {
		hash := v2.HashTags(map[string]string{"": ""})

		Expect(hash).To(HaveLen(2 * hexDigestLen))
		Expect(regexp.MustCompile(`^[0-9a-f]+$`).MatchString(hash)).To(BeTrue())
	})

	It("returns different hashes when a tag is added", func() {
		Expect(v2.HashTags(map[string]string{"a": "1"})).
			NotTo(Equal(v2.HashTags(map[string]string{"a": "1", "b": "2"})))
	})
})

func BenchmarkHashTags(b *testing.B) {
	for _, size := range []int{0, 1, 5, 10, 25, 100} {
		tags := make(map[string]string, size)
		for i := 0; i < size; i++ {
			tags[fmt.Sprintf("tag-key-%d", i)] = fmt.Sprintf("tag-value-%d", i)
		}

		b.Run(fmt.Sprintf("tags=%d", size), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				v2.HashTags(tags)
			}
		})
	}
}
