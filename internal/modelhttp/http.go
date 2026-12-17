// Package modelhttp enforces the HTTP envelope at the model transport boundary.
package modelhttp

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"pancakes-harness/internal/assembler"
)

var ErrBudgetExceeded = errors.New("HTTP request exceeds 14336-byte envelope budget")

// Match Request.Write or WriteProxy: HTTP/1.1 without automatic gzip headers.
var defaultTransport = &http.Transport{
	Proxy:                  http.ProxyFromEnvironment,
	TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{},
	DisableCompression:     true,
	MaxResponseHeaderBytes: 32 << 10,
	IdleConnTimeout:        30 * time.Second,
}

type counter int

func (n *counter) Write(p []byte) (int, error) {
	*n += counter(len(p))
	return len(p), nil
}

// Measure serializes a copy of a replayable JSON POST, leaving the original
// body ready for the network. Include auth synthesized by http.Client.
func Measure(req *http.Request) (assembler.Measurement, error) {
	return measure(req, defaultTransport)
}

// MeasureForClient includes custom transport settings and current cookies
// when selecting a batch. RoundTrip checks again with the actual headers.
func MeasureForClient(client *http.Client, req *http.Request) (assembler.Measurement, error) {
	if client.Jar != nil {
		req = req.Clone(req.Context())
		for _, cookie := range client.Jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
	}
	base := transportFor(client)
	return measure(withEncoding(req, base), base)
}

func measure(req *http.Request, base http.RoundTripper) (assembler.Measurement, error) {
	if req.GetBody == nil {
		return assembler.Measurement{}, errors.New("expected a replayable model request")
	}
	probe := req.Clone(req.Context())
	if tr, ok := base.(*http.Transport); ok {
		// Request.Write emits the same Connection header as a transport
		// with keep-alives disabled, including when close is already set.
		probe.Close = probe.Close || tr.DisableKeepAlives
	}
	if user := probe.URL.User; user != nil && probe.Header.Get("Authorization") == "" {
		password, _ := user.Password()
		probe.SetBasicAuth(user.Username(), password)
	}
	write := probe.Write
	line := len(req.Method) + 1 + len(req.URL.RequestURI()) + len(" HTTP/1.1\r\n")
	// HTTP forward proxies receive an absolute target. HTTPS tunnels and
	// SOCKS proxies carry the original origin-form model request.
	if tr, ok := base.(*http.Transport); ok && tr.Proxy != nil && req.URL.Scheme == "http" {
		proxy, err := tr.Proxy(req)
		if err != nil {
			return assembler.Measurement{}, err
		}
		if proxy != nil && proxy.Scheme != "socks5" && proxy.Scheme != "socks5h" {
			write = probe.WriteProxy
			line += len(req.URL.Scheme) + len("://") + len(req.Host)
			if user := proxy.User; user != nil {
				password, _ := user.Password()
				auth := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
				// net/http writes proxy URL credentials as an extra header,
				// alongside any values already supplied by the caller.
				probe.Header.Add("Proxy-Authorization", "Basic "+auth)
			}
		}
	}
	body, err := req.GetBody()
	if err != nil {
		return assembler.Measurement{}, err
	}
	probe.Body = body
	var size counter
	if err := write(&size); err != nil {
		return assembler.Measurement{}, err
	}
	overhead := int(size) - int(req.ContentLength)
	return assembler.Measurement{
		RequestLineBytes: line,
		HeaderBytes:      overhead - line,
		BodyBytes:        int(req.ContentLength),
		EnvelopeBytes:    int(size),
		BodyBudgetBytes:  max(0, assembler.MaxEnvelopeBytes-overhead-assembler.SafetyMarginBytes),
	}, nil
}

type boundedTransport struct{ base http.RoundTripper }

func withEncoding(req *http.Request, base http.RoundTripper) *http.Request {
	// An injected transport (e.g. custom TLS) may otherwise add gzip
	// after measurement. The default transport disables it.
	if tr, ok := base.(*http.Transport); ok && !tr.DisableCompression && req.Header.Get("Accept-Encoding") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Accept-Encoding", "identity")
	}
	return req
}

// Check after http.Client adds cookies and credentials. No redirected request
// can be sent under the size measurement of an earlier request.
func (t boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = withEncoding(req, t.base)
	if req.ContentLength > assembler.MaxEnvelopeBytes {
		req.Body.Close()
		return nil, ErrBudgetExceeded
	}
	m, err := measure(req, t.base)
	if err != nil || m.EnvelopeBytes > assembler.MaxEnvelopeBytes {
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrBudgetExceeded
	}
	return t.base.RoundTrip(req)
}

func transportFor(client *http.Client) http.RoundTripper {
	if client.Transport != nil {
		return client.Transport
	}
	return defaultTransport
}

func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	c := *client
	c.Transport = boundedTransport{base: transportFor(client)}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.Do(req)
}
