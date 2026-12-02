package engine

import (
	"net/http"
	"sync"
	"time"

	"monAI/internal/httpx"
)

// httpRequest/httpResponse aliases exist so the Engine struct can name the
// client type without importing net/http in its public surface. They are used
// only through sharedHTTPClient.
type httpRequest = http.Request
type httpResponse = http.Response

var (
	clientOnce sync.Once
	client     *http.Client
)

// sharedHTTPClient returns the process-wide provider client (bounded pool,
// header timeout) so adapters never build a client per fetch.
func sharedHTTPClient() *http.Client {
	clientOnce.Do(func() {
		client = httpx.NewClient(30 * time.Second)
	})
	return client
}

// SetHTTPClient overrides the shared client (tests).
func SetHTTPClient(c *http.Client) {
	clientOnce.Do(func() {})
	client = c
}
