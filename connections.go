package singleserve

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// unusedConnectionGrace lets a request that is already on its way arrive after
// shutdown begins.
const unusedConnectionGrace = 100 * time.Millisecond

// unusedConnections tracks connections that have not delivered a request.
// Browsers open spare connections, and http.Server.Shutdown treats each one as
// busy for about five seconds, which is the whole drain limit.
type unusedConnections struct {
	mu          sync.Mutex
	connections map[net.Conn]struct{}
	closed      bool
}

// track is an http.Server ConnState hook. The server reports StateActive once
// it has read a request's headers, so later states are never closed here.
func (u *unusedConnections) track(connection net.Conn, state http.ConnState) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if state != http.StateNew {
		delete(u.connections, connection)
		return
	}
	if u.closed {
		_ = connection.Close()
		return
	}
	if u.connections == nil {
		u.connections = make(map[net.Conn]struct{})
	}
	u.connections[connection] = struct{}{}
}

// close ends every unused connection, and any the server reports afterwards.
func (u *unusedConnections) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	for connection := range u.connections {
		_ = connection.Close()
	}
	clear(u.connections)
}

func (u *unusedConnections) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.connections)
}
