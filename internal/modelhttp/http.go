// Package modelhttp enforces the HTTP envelope at the model transport boundary.
package modelhttp

import (
	"crypto/tls"
	"errors"
	"net/http"
	"time"

	"pancakes-harness/internal/assembler"
)

var ErrBudgetExceeded = errors.New("HTTP request exceeds 14336-byte envelope budget")

// Match Request.Write: direct HTTP/1.1, without automatic gzip headers.
var direct = &http.Transport{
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
	if req.GetBody == nil {
		return assembler.Measurement{}, errors.New("expected a replayable model request")
	}
	probe := req.Clone(req.Context())
	if user := probe.URL.User; user != nil && probe.Header.Get("Authorization") == "" {
		password, _ := user.Password()
		probe.SetBasicAuth(user.Username(), password)
	}
	body, err := req.GetBody()
	if err != nil {
		return assembler.Measurement{}, err
	}
	probe.Body = body
	var size counter
	if err := probe.Write(&size); err != nil {
		return assembler.Measurement{}, err
	}
	line := len(req.Method) + 1 + len(req.URL.RequestURI()) + len(" HTTP/1.1\r\n")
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

// Check after http.Client adds cookies and credentials. No redirected request
// can be sent under the size measurement of an earlier request.
func (t boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// An injected transport (e.g. custom TLS) may otherwise add gzip
	// after measurement. The default direct transport disables it.
	if tr, ok := t.base.(*http.Transport); ok && !tr.DisableCompression && req.Header.Get("Accept-Encoding") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Accept-Encoding", "identity")
	}
	if req.ContentLength > assembler.MaxEnvelopeBytes {
		req.Body.Close()
		return nil, ErrBudgetExceeded
	}
	m, err := Measure(req)
	if err != nil || m.EnvelopeBytes > assembler.MaxEnvelopeBytes {
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrBudgetExceeded
	}
	return t.base.RoundTrip(req)
}

func Do(client *http.Client, req *http.Request) (*http.Response, error) {
	c := *client
	base := c.Transport
	if base == nil {
		base = direct
	}
	c.Transport = boundedTransport{base: base}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.Do(req)
}
