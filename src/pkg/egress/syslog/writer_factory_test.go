package syslog_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"time"

	v2 "code.cloudfoundry.org/loggregator-agent-release/src/pkg/ingress/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metricsHelpers "code.cloudfoundry.org/go-metric-registry/testhelpers"
	"code.cloudfoundry.org/loggregator-agent-release/src/pkg/egress/syslog"
)

func generateCAPEM() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).ToNot(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tenant-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).ToNot(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

var _ = Describe("EgressFactory", func() {
	var (
		f         syslog.WriterFactory
		sm        *metricsHelpers.SpyMetricsRegistry
		logClient v2.LogClient
	)

	BeforeEach(func() {
		sm = metricsHelpers.NewMetricsRegistry()
		f = syslog.NewWriterFactory(&tls.Config{}, &tls.Config{}, syslog.NetworkTimeoutConfig{}, sm) //nolint:gosec
	})

	Context("when the url begins with https", func() {
		It("returns an single https writer", func() {
			url, err := url.Parse("https://syslog.example.com")
			Expect(err).ToNot(HaveOccurred())
			urlBinding := &syslog.URLBinding{
				URL: url,
			}

			writer, err := f.NewWriter(urlBinding, logClient)
			Expect(err).ToNot(HaveOccurred())

			retryWriter, ok := writer.(*syslog.RetryWriter)
			Expect(ok).To(BeTrue())

			_, ok = retryWriter.Writer.(*syslog.HTTPSWriter)
			Expect(ok).To(BeTrue())
		})
	})

	Context("when the url begins with https and enables batching", func() {
		It("returns an single https batch writer", func() {
			url, err := url.Parse("https-batch://syslog.example.com")
			Expect(err).ToNot(HaveOccurred())
			urlBinding := &syslog.URLBinding{
				URL: url,
			}

			writer, err := f.NewWriter(urlBinding, logClient)
			Expect(err).ToNot(HaveOccurred())

			_, ok := writer.(*syslog.HTTPSBatchWriter)
			Expect(ok).To(BeTrue())
		})
	})

	Context("when the url begins with syslog://", func() {
		It("returns a tcp writer", func() {
			url, err := url.Parse("syslog://syslog.example.com")
			Expect(err).ToNot(HaveOccurred())
			urlBinding := &syslog.URLBinding{
				URL: url,
			}

			writer, err := f.NewWriter(urlBinding, logClient)
			Expect(err).ToNot(HaveOccurred())

			retryWriter, ok := writer.(*syslog.RetryWriter)
			Expect(ok).To(BeTrue())

			_, ok = retryWriter.Writer.(*syslog.TCPWriter)
			Expect(ok).To(BeTrue())
		})
	})

	Context("when the url begins with syslog-tls://", func() {
		It("returns a syslog-tls writer", func() {
			url, err := url.Parse("syslog-tls://syslog.example.com")
			Expect(err).ToNot(HaveOccurred())
			urlBinding := &syslog.URLBinding{
				URL: url,
			}

			writer, err := f.NewWriter(urlBinding, logClient)
			Expect(err).ToNot(HaveOccurred())

			retryWriter, ok := writer.(*syslog.RetryWriter)
			Expect(ok).To(BeTrue())

			_, ok = retryWriter.Writer.(*syslog.TLSWriter)
			Expect(ok).To(BeTrue())
		})

		Context("when the private key is not passed", func() {
			It("the certificate is ignored", func() {
				url, err := url.Parse("syslog-tls://syslog.example.com")
				Expect(err).ToNot(HaveOccurred())
				urlBinding := &syslog.URLBinding{
					URL:         url,
					Certificate: []byte("invalid-certificate"),
				}

				_, err = f.NewWriter(urlBinding, logClient)
				Expect(err).ToNot(HaveOccurred())
			})
		})

		Context("when the certificate is not passed", func() {
			It("the private key is ignored", func() {
				url, err := url.Parse("syslog-tls://syslog.example.com")
				Expect(err).ToNot(HaveOccurred())
				urlBinding := &syslog.URLBinding{
					URL:        url,
					PrivateKey: []byte("invalid-private-key"),
				}

				_, err = f.NewWriter(urlBinding, logClient)
				Expect(err).ToNot(HaveOccurred())
			})
		})
	})

	Context("when a binding supplies a CA", func() {
		var (
			internalCfg, externalCfg *tls.Config
			basePool                 *x509.CertPool
			ca                       []byte
		)

		BeforeEach(func() {
			// Mirror syslog_agent.go, where both configs share a single pool.
			shared := x509.NewCertPool()
			internalCfg = &tls.Config{RootCAs: shared} //nolint:gosec
			externalCfg = &tls.Config{RootCAs: shared} //nolint:gosec
			basePool = shared.Clone()
			f = syslog.NewWriterFactory(internalCfg, externalCfg, syslog.NetworkTimeoutConfig{}, sm)
			ca = generateCAPEM()
		})

		DescribeTable("does not add the CA to the factory's shared trust pool",
			func(scheme string, internalTLS bool) {
				u, err := url.Parse(scheme + "://syslog.example.com")
				Expect(err).ToNot(HaveOccurred())

				_, err = f.NewWriter(&syslog.URLBinding{URL: u, CA: ca, InternalTls: internalTLS}, logClient)
				Expect(err).ToNot(HaveOccurred())

				Expect(externalCfg.RootCAs.Equal(basePool)).To(BeTrue())
				Expect(internalCfg.RootCAs.Equal(basePool)).To(BeTrue())
			},
			Entry("syslog-tls external", "syslog-tls", false),
			Entry("syslog-tls internal", "syslog-tls", true),
			Entry("https external", "https", false),
			Entry("https internal", "https", true),
		)

		It("accepts a CA when the base config has no RootCAs", func() {
			f = syslog.NewWriterFactory(&tls.Config{}, &tls.Config{}, syslog.NetworkTimeoutConfig{}, sm) //nolint:gosec
			u, err := url.Parse("syslog-tls://syslog.example.com")
			Expect(err).ToNot(HaveOccurred())

			_, err = f.NewWriter(&syslog.URLBinding{URL: u, CA: ca}, logClient)
			Expect(err).ToNot(HaveOccurred())
		})
	})

	DescribeTable("Errors",
		func(u string, certFail bool, caFail bool, expectedErr string) {
			url, err := url.Parse(u)
			Expect(err).ToNot(HaveOccurred())
			urlBinding := &syslog.URLBinding{
				URL: url,
			}

			if certFail {
				urlBinding.Certificate = []byte("invalid-cert")
				urlBinding.PrivateKey = []byte("invalid-key")
			}

			if caFail {
				urlBinding.CA = []byte("invalid-ca")
			}

			_, err = f.NewWriter(urlBinding, logClient)

			Expect(err).To(MatchError(expectedErr))
		},
		Entry("When the scheme is invalid", "invalid://syslog.example.com", false, false, `"invalid://syslog.example.com": unsupported protocol: "invalid"`),
		Entry("When the scheme is https and the cert/key pair is invalid", "https://username:password@syslog.example.com", true, false, `"https://syslog.example.com": failed to load certificate: tls: failed to find any PEM data in certificate input`),
		Entry("When the scheme is https and the CA is invalid", "https://username:password@syslog.example.com", false, true, `"https://syslog.example.com": failed to load root CA`),
		Entry("When the scheme is syslog-tls and the cert/key pair is invalid", "syslog-tls://username:password@syslog.example.com", true, false, `"syslog-tls://syslog.example.com": failed to load certificate: tls: failed to find any PEM data in certificate input`),
		Entry("When the scheme is syslog-tls and the CA is invalid", "syslog-tls://username:password@syslog.example.com", false, true, `"syslog-tls://syslog.example.com": failed to load root CA`),
	)

	DescribeTable("Metrics",
		func(u string, aggregate bool) {
			url, err := url.Parse(u)
			Expect(err).ToNot(HaveOccurred())
			appID := "app-id"
			tags := map[string]string{"direction": "egress", "drain_scope": "app", "drain_url": u}
			if aggregate {
				appID = ""
				tags["drain_scope"] = "aggregate"
			}
			urlBinding := &syslog.URLBinding{
				URL:   url,
				AppID: appID,
			}

			_, err = f.NewWriter(urlBinding, logClient)
			Expect(err).ToNot(HaveOccurred())

			metric := sm.GetMetric("egress", tags)
			Expect(metric).ToNot(BeNil())
		},
		Entry("For https aggregate drain", "https://syslog.example.com", true),
		Entry("For https app drain", "https://syslog.example.com", false),
		Entry("For syslog aggregate drain", "syslog://syslog.example.com", true),
		Entry("For syslog app drain", "syslog://syslog.example.com", false),
		Entry("For syslog-tls aggregate drain", "syslog-tls://syslog.example.com", true),
		Entry("For syslog-tls app drain", "syslog-tls://syslog.example.com", false),
	)
})
