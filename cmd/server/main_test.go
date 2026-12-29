package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestServeWithShutdownWaitsForInFlightRequest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	inHandler := make(chan struct{})
	release := make(chan struct{})
	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(inHandler)
			<-release
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("done"))
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	afterCalled := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- serveWithShutdown(ctx, httpSrv, func() error {
			return httpSrv.Serve(ln)
		}, nil, 5*time.Second, func() {
			close(afterCalled)
		})
	}()

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	<-inHandler
	cancel()

	select {
	case err := <-serveErrCh:
		t.Fatalf("serveWithShutdown returned early while request was still active: %v", err)
	case <-afterCalled:
		t.Fatal("afterShutdown ran before active request finished")
	case <-time.After(150 * time.Millisecond):
	}

	close(release)

	select {
	case err := <-errCh:
		t.Fatalf("HTTP GET failed during graceful shutdown: %v", err)
	case resp := <-respCh:
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HTTP response")
	}

	select {
	case err := <-serveErrCh:
		if err != nil {
			t.Fatalf("serveWithShutdown error = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for serveWithShutdown")
	}

	select {
	case <-afterCalled:
	default:
		t.Fatal("expected afterShutdown to run before serveWithShutdown returned")
	}
}
