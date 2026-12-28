//go:build testing

package magitrickle

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"magitrickle/api"
	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

// A manual sync of a dead source can take 30 seconds. Shutdown alone waits for
// it, and the init script would give up before the daemon exits.
func TestStoppingCancelsDownloadsOfRunningRequests(t *testing.T) {
	id := intID.ID{1}
	started := make(chan struct{})
	a := &App{
		config:        constant.DefaultAppConfig,
		subscriptions: []*models.Subscription{{ID: id, URL: "https://dead.example/list", Enable: true}},
		subscriptionFetch: func(ctx context.Context, _, _ string) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	a.config.HTTPWeb.Host.Address = "127.0.0.1"
	a.config.HTTPWeb.Host.Port = 0
	a.publishConfigLocked()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server, err := api.SetupHTTP(ctx, a, make(chan error, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0") // The server's own port is not exposed.
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()

	status := make(chan int, 1)
	go func() {
		response, err := http.Post("http://"+listener.Addr().String()+"/api/v1/subscriptions/"+id.String()+"/sync", "application/json", nil)
		if err != nil {
			status <- 0
			return
		}
		_ = response.Body.Close()
		status <- response.StatusCode
	}()
	select {
	case <-started:
	case code := <-status:
		t.Fatalf("no download was started: status %d", code)
	}
	cancel()
	shutdown, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if err := server.Shutdown(shutdown); err != nil {
		t.Fatal("the running download held up the shutdown:", err)
	}
	if code := <-status; code < 400 {
		t.Fatalf("a cancelled sync reported status %d", code)
	}
}
