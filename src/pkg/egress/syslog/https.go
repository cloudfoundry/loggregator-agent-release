package syslog

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	"code.cloudfoundry.org/go-loggregator/v10/rpc/loggregator_v2"
	metrics "code.cloudfoundry.org/go-metric-registry"
	"code.cloudfoundry.org/loggregator-agent-release/src/pkg/egress"
	"github.com/valyala/fasthttp"
)

type HTTPSWriter struct {
	hostname        string
	appID           string
	url             *url.URL
	client          *fasthttp.Client
	egressMetric    metrics.Counter
	syslogConverter *Converter
}

func NewHTTPSWriter(
	binding *URLBinding,
	netConf NetworkTimeoutConfig,
	tlsConf *tls.Config,
	dialer *fasthttp.TCPDialer,
	egressMetric metrics.Counter,
	c *Converter,
) egress.WriteCloser {

	client := httpClient(netConf, tlsConf, dialer)
	return &HTTPSWriter{
		url:             binding.URL,
		appID:           binding.AppID,
		hostname:        binding.Hostname,
		client:          client,
		egressMetric:    egressMetric,
		syslogConverter: c,
	}
}

func (w *HTTPSWriter) sendHttpRequest(msg []byte, msgCount float64) error {
	req := fasthttp.AcquireRequest()
	req.SetRequestURI(w.url.String())
	req.Header.SetMethod("POST")
	req.Header.SetContentType("text/plain")
	req.SetBody(msg)

	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	err := w.client.Do(req, resp)
	if err != nil {
		return w.sanitizeError(w.url, err)
	}

	if resp.StatusCode() < 200 || resp.StatusCode() > 299 {
		return fmt.Errorf("syslog Writer: Post responded with %d status code", resp.StatusCode())
	}

	w.egressMetric.Add(msgCount)

	return nil
}

func (w *HTTPSWriter) Write(env *loggregator_v2.Envelope) error {
	msgs, err := w.syslogConverter.ToRFC5424(env, w.hostname)
	if err != nil {
		log.Printf("failed to parse syslog, dropping faulty message, err: %s", err)
		return nil
	}

	for _, msg := range msgs {
		err = w.sendHttpRequest(msg, 1)
		if err != nil {
			return err
		}
	}

	return nil
}

func (*HTTPSWriter) sanitizeError(u *url.URL, err error) error {
	if u == nil || u.User == nil {
		return err
	}

	if user := u.User.Username(); user != "" {
		err = errors.New(strings.ReplaceAll(err.Error(), user, "<REDACTED>"))
	}

	if p, ok := u.User.Password(); ok {
		err = errors.New(strings.ReplaceAll(err.Error(), p, "<REDACTED>"))
	}
	return err
}

func (*HTTPSWriter) Close() error {
	return nil
}

// maxResponseBodySize bounds the response body fasthttp will buffer for
// tenant-controlled drains across Content-Length, chunked, and read-to-EOF
// paths. StreamResponseBody must not be enabled because it ignores this limit.
const maxResponseBodySize = 4096

// httpClient builds the fasthttp client for HTTPS drains. When netConf has an
// IPChecker, dials go through dialer so the blacklist is enforced; callers
// pass one dialer shared by all writers (one DNS cache, one concurrency
// limit). A nil dialer makes httpClient build its own. Without an IPChecker
// the dialer is ignored and fasthttp's default dialer is used.
func httpClient(netConf NetworkTimeoutConfig, tlsConf *tls.Config, dialer *fasthttp.TCPDialer) *fasthttp.Client {
	client := &fasthttp.Client{
		MaxConnsPerHost:     5,
		MaxIdleConnDuration: 90 * time.Second,
		MaxResponseBodySize: maxResponseBodySize,
		TLSConfig:           tlsConf,
		ReadTimeout:         20 * time.Second,
		WriteTimeout:        20 * time.Second,
	}

	if netConf.IPChecker != nil {
		// Keep fasthttp's dialer (DNS cache, round-robin, concurrency limit)
		// and enforce the blacklist inside its resolver.
		if dialer == nil {
			dialer = checkedTCPDialer(netConf)
		}
		client.DialTimeout = func(addr string, timeout time.Duration) (net.Conn, error) {
			// Mirrors fasthttp's default dial selection (callDialFunc). addr
			// already carries a port: Client.Do adds it before dialing.
			if timeout > 0 {
				return dialer.DialTimeout(addr, timeout)
			}
			return dialer.Dial(addr)
		}
	}

	return client
}
