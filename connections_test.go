package singleserve

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// promptShutdown is far above the unused-connection grace and far below the
// five-second drain limit that an unused connection used to consume.
const promptShutdown = 2 * time.Second

func dialLaunch(t *testing.T, launch *Launch, payload string) net.Conn {
	t.Helper()
	connection, err := net.Dial("tcp", launch.Address())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	if payload != "" {
		if _, err := io.WriteString(connection, payload); err != nil {
			t.Fatal(err)
		}
	}
	return connection
}

func waitForNewConnections(t *testing.T, server *Server, want int) {
	t.Helper()
	deadline := time.Now().Add(promptShutdown)
	for time.Now().Before(deadline) {
		if server.unused.count() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("new connections = %d, want %d", server.unused.count(), want)
}

func TestShutdownDoesNotWaitForConnectionsWithoutARequest(t *testing.T) {
	for name, payload := range map[string]string{
		"silent":              "",
		"unfinished headers":  "GET / HTTP/1.1\r\nHost: local",
		"unfinished new line": "GET /",
	} {
		t.Run(name, func(t *testing.T) {
			server, err := New(Options{Handler: http.NotFoundHandler()})
			if err != nil {
				t.Fatal(err)
			}
			launch, err := server.Start(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			dialLaunch(t, launch, payload)
			dialLaunch(t, launch, payload)
			waitForNewConnections(t, server, 2)

			started := time.Now()
			if err := launch.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown after %v: %v", time.Since(started), err)
			}
			if elapsed := time.Since(started); elapsed > promptShutdown {
				t.Fatalf("Shutdown took %v", elapsed)
			}
			waitForNewConnections(t, server, 0)
		})
	}
}

func TestShutdownFinishesActiveRequestBesideUnusedConnection(t *testing.T) {
	handling := make(chan struct{})
	release := make(chan struct{})
	server, err := New(Options{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(handling)
		<-release
		_, _ = io.WriteString(w, "finished")
	})})
	if err != nil {
		t.Fatal(err)
	}
	launch, err := server.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		body string
		err  error
	}
	responses := make(chan outcome, 1)
	go func() {
		response, err := launch.Client().Get(launch.BaseURL())
		if err != nil {
			responses <- outcome{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		responses <- outcome{body: string(body), err: err}
	}()
	select {
	case <-handling:
	case got := <-responses:
		t.Fatalf("request failed before its handler started: %v", got.err)
	}
	dialLaunch(t, launch, "")

	stopped := make(chan error, 1)
	go func() { stopped <- launch.Shutdown(context.Background()) }()
	select {
	case err := <-stopped:
		t.Fatalf("Shutdown returned before the active request finished: %v", err)
	case <-time.After(3 * unusedConnectionGrace):
	}
	close(release)
	if got := <-responses; got.err != nil || got.body != "finished" {
		t.Fatalf("active request = %q, %v", got.body, got.err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
}

func TestDrainTimeoutIsReturnedBesideUnusedConnection(t *testing.T) {
	handling := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	server, err := New(Options{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(handling)
		<-release
	})})
	if err != nil {
		t.Fatal(err)
	}
	server.drainTimeout = 3 * unusedConnectionGrace
	launch, err := server.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	requestDone := make(chan error, 1)
	go func() {
		response, err := launch.Client().Get(launch.BaseURL())
		if err == nil {
			err = response.Body.Close()
		}
		requestDone <- err
	}()
	select {
	case <-handling:
	case err := <-requestDone:
		t.Fatalf("request failed before its handler started: %v", err)
	}
	dialLaunch(t, launch, "")
	if err := launch.Shutdown(context.Background()); err == nil || !strings.Contains(err.Error(), "graceful shutdown") {
		t.Fatalf("Shutdown error = %v", err)
	}
}

func TestUnusedConnectionsTracksOnlyConnectionsBeforeTheirFirstRequest(t *testing.T) {
	open := func() (net.Conn, func() bool) {
		local, remote := net.Pipe()
		t.Cleanup(func() { _, _ = local.Close(), remote.Close() })
		return local, func() bool {
			_ = remote.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
			_, err := remote.Read(make([]byte, 1))
			return err == io.EOF
		}
	}
	unused := &unusedConnections{}
	silent, silentClosed := open()
	active, activeClosed := open()
	idle, idleClosed := open()
	gone, _ := open()
	for _, connection := range []net.Conn{silent, active, idle, gone} {
		unused.track(connection, http.StateNew)
	}
	unused.track(active, http.StateActive)
	unused.track(idle, http.StateActive)
	unused.track(idle, http.StateIdle)
	unused.track(gone, http.StateClosed)
	if got := unused.count(); got != 1 {
		t.Fatalf("tracked connections = %d", got)
	}

	unused.close()
	if !silentClosed() || activeClosed() || idleClosed() {
		t.Fatal("close did not end only the connection without a request")
	}
	// A connection accepted just before the listener closed is reported late.
	late, lateClosed := open()
	unused.track(late, http.StateNew)
	if !lateClosed() || unused.count() != 0 {
		t.Fatal("late connection was left open")
	}
}
