package syslog

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"

	metrics "code.cloudfoundry.org/go-metric-registry"
	"code.cloudfoundry.org/loggregator-agent-release/src/pkg/egress"
	v2 "code.cloudfoundry.org/loggregator-agent-release/src/pkg/ingress/v2"
	"github.com/valyala/fasthttp"
)

type metricClient interface {
	NewCounter(name, helpText string, o ...metrics.MetricOption) metrics.Counter
}

type WriterFactoryError struct {
	Message string
	URL     *url.URL
}

func NewWriterFactoryErrorf(u *url.URL, format string, a ...any) error {
	return WriterFactoryError{
		URL:     u,
		Message: fmt.Sprintf(format, a...),
	}
}

func (e WriterFactoryError) anonymizedURL() *url.URL {
	u := *e.URL
	u.User = nil
	u.RawQuery = ""
	return &u
}

func (e WriterFactoryError) Error() string {
	return fmt.Sprintf("%q: %s", e.anonymizedURL(), e.Message)
}

type WriterFactory struct {
	internalTlsConfig *tls.Config
	externalTlsConfig *tls.Config
	netConf           NetworkTimeoutConfig
	m                 metricClient
	ipChecker         IPChecker
	// httpDialer is created once and shared by every per-app HTTPS writer, so
	// the DNS cache and the 1000-dial limit are global, as with fasthttp's
	// default dialer. Nil when there is no ipChecker.
	httpDialer *fasthttp.TCPDialer
}

func NewWriterFactory(internalTlsConfig *tls.Config, externalTlsConfig *tls.Config, netConf NetworkTimeoutConfig, m metricClient, ipChecker IPChecker) WriterFactory {
	var httpDialer *fasthttp.TCPDialer
	if ipChecker != nil {
		netConf := netConf
		netConf.IPChecker = ipChecker
		httpDialer = checkedTCPDialer(netConf)
	}
	return WriterFactory{
		internalTlsConfig: internalTlsConfig,
		externalTlsConfig: externalTlsConfig,
		netConf:           netConf,
		m:                 m,
		ipChecker:         ipChecker,
		httpDialer:        httpDialer,
	}
}

func (f WriterFactory) NewWriter(ub *URLBinding, appLogClient v2.LogClient) (egress.WriteCloser, error) {
	tlsCfg := f.externalTlsConfig.Clone()
	if ub.InternalTls {
		tlsCfg = f.internalTlsConfig.Clone()
	}
	if len(ub.Certificate) > 0 && len(ub.PrivateKey) > 0 {
		cert, err := tls.X509KeyPair(ub.Certificate, ub.PrivateKey)
		if err != nil {
			errorMessage := err.Error()
			err = NewWriterFactoryErrorf(ub.URL, "failed to load certificate: %s", errorMessage)
			return nil, err
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	if len(ub.CA) > 0 {
		// tls.Config.Clone is shallow: RootCAs is shared with the factory's base
		// config, so copy the pool before adding this drain's CA to it.
		// The agent always sets RootCAs (see drainTLSConfig), so the nil case only
		// arises for factories built without a pool, e.g. in tests.
		if tlsCfg.RootCAs == nil {
			// A test scenario
			tlsCfg.RootCAs = x509.NewCertPool()
		} else {
			tlsCfg.RootCAs = tlsCfg.RootCAs.Clone()
		}
		ok := tlsCfg.RootCAs.AppendCertsFromPEM(ub.CA)
		if !ok {
			err := NewWriterFactoryErrorf(ub.URL, "failed to load root CA")
			return nil, err
		}
	}

	netConf := f.netConf
	if ub.AppID != "" {
		netConf.IPChecker = f.ipChecker
	} else {
		netConf.IPChecker = nil
	}

	drainScope := "app"
	if ub.AppID == "" {
		drainScope = "aggregate"
	}
	anonymousURL := redactedURL(ub.URL)
	egressMetric := f.m.NewCounter(
		"egress",
		"Total number of envelopes successfully egressed.",
		metrics.WithMetricLabels(map[string]string{
			"direction":   "egress",
			"drain_scope": drainScope,
			"drain_url":   anonymousURL.String(),
		}),
	)

	var o []ConverterOption
	if ub.OmitMetadata {
		o = append(o, WithoutSyslogMetadata())
	}
	converter := NewConverter(o...)

	var w egress.WriteCloser
	switch ub.URL.Scheme {
	case "https":
		w = NewHTTPSWriter(
			ub,
			netConf,
			tlsCfg,
			f.httpDialer,
			egressMetric,
			converter,
		)
	case "https-batch":
		w = NewHTTPSBatchWriter(
			ub,
			netConf,
			tlsCfg,
			f.httpDialer,
			egressMetric,
			converter,
		)
	case "syslog":
		w = NewTCPWriter(
			ub,
			netConf,
			egressMetric,
			converter,
			appLogClient,
		)
	case "syslog-tls":
		w = NewTLSWriter(
			ub,
			netConf,
			tlsCfg,
			egressMetric,
			converter,
			appLogClient,
		)
	}

	if w == nil {
		return nil, NewWriterFactoryErrorf(ub.URL, "unsupported protocol: %q", ub.URL.Scheme)
	}

	if rw, ok := w.(InternalRetryWriter); ok {
		rw.ConfigureRetry(
			ExponentialDuration,
			maxRetries)
		return w, nil
	}

	return NewRetryWriter(
		ub,
		ExponentialDuration,
		maxRetries,
		w,
	)
}
