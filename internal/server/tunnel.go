package server

import (
	"bufio"
	"crypto/tls"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

// Proxy mode (-proxy). A client with HTTPS_PROXY=http://<mockapot> sends
// "CONNECT api.stripe.com:443"; we answer 200, finish TLS ourselves with a
// leaf certificate for that host signed by the local CA, and serve the
// requests inside the tunnel through the normal chain (stub, state, git, rec,
// spec, llm, miss). Plain HTTP through the proxy arrives as an absolute URL
// ("GET http://host/path") and needs nothing special.
//
// Only HTTP/1.1 is offered inside the tunnel (ALPN "http/1.1"): every client
// falls back to it, and one connection per tunnel keeps this small.

// proxied reports a request that came through the proxy: its URL names a host.
func proxied(r *http.Request) bool { return r.URL.Host != "" }

func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	if s.CA == nil {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"mockapot": "CONNECT needs proxy mode: start with -proxy"})
		return
	}
	host := r.URL.Hostname()
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "cannot hijack", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		conn.Close()
		return
	}
	tc := tls.Server(&bufConn{Conn: conn, r: buf.Reader}, &tls.Config{
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := h.ServerName // SNI; absent when the client dials an IP
			if name == "" {
				name = host
			}
			return s.CA.Leaf(name)
		},
	})
	if err := tc.Handshake(); err != nil {
		// Usually a client that does not trust the CA: say so once per tunnel.
		log.Printf("proxy: TLS with client for %s failed: %v (the client must trust the CA: GET /__admin/ca.pem)", host, err)
		tc.Close()
		return
	}
	inner := http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		q.URL.Scheme, q.URL.Host = "https", q.Host
		if q.URL.Host == "" {
			q.URL.Host = host
		}
		q.RemoteAddr = r.RemoteAddr
		s.ServeHTTP(w, q)
	})
	srv := &http.Server{Handler: inner, ReadHeaderTimeout: 30 * time.Second, ErrorLog: log.Default()}
	srv.Serve(newOneConn(tc))
}

// bufConn reads first what the hijacked bufio.Reader already holds.
type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// oneConn is a listener that hands out one connection, then waits for it to
// close so http.Server.Serve returns.
type oneConn struct {
	c    net.Conn
	once sync.Once
	done chan struct{}
	used bool
}

func newOneConn(c net.Conn) *oneConn {
	l := &oneConn{done: make(chan struct{})}
	l.c = &closeConn{Conn: c, onClose: func() { l.once.Do(func() { close(l.done) }) }}
	return l
}

func (l *oneConn) Accept() (net.Conn, error) {
	if !l.used {
		l.used = true
		return l.c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.c.LocalAddr() }

type closeConn struct {
	net.Conn
	onClose func()
}

func (c *closeConn) Close() error { c.onClose(); return c.Conn.Close() }
