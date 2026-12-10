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
	clientMu sync.Mutex
	clients  = map[time.Duration]*http.Client{}
)

// sharedHTTPClient returns the process-wide provider client for one timeout
// (bounded pool, header timeout) so adapters never build a client per fetch
// and engines with the same configured timeout reuse connections.
func sharedHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	clientMu.Lock()
	defer clientMu.Unlock()
	if c, ok := clients[timeout]; ok {
		return c
	}
	c := httpx.NewClient(timeout)
	clients[timeout] = c
	return c
}
