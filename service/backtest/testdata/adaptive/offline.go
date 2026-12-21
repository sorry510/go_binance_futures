// Included only by scripts/bench-adaptive.py through a Go build overlay.
package historicalmarket

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

type offlineTransport struct{}

func (offlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// Allow the normal Trades fallback when no 1s archive is available.
	if !strings.Contains(r.URL.Path, "/klines/") {
		return nil, fmt.Errorf("missing verified local archive %s", r.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found",
		Body: io.NopCloser(strings.NewReader("")), Request: r, Header: http.Header{}}, nil
}

func NewOfflineBenchmarkProvider(dir string) (ResolutionProvider, error) {
	client, err := NewPublicDataClient(PublicDataClientConfig{
		CacheDir: dir, HTTPClient: &http.Client{Transport: offlineTransport{}},
	})
	if err != nil {
		return nil, err
	}
	p, err := NewAdaptiveResolutionProvider(NewRepository(nil), client)
	if err != nil {
		client.Close()
		return nil, err
	}
	p.writeSparse = false
	return p, nil
}
