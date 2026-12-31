package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"
)

// waitForBackend is how long a new connection is held while no copy of the app is up. Restarts
// then look like a slow request instead of a refused one.
const waitForBackend = 30 * time.Second

// proxy owns one public address and forwards each new connection to the current backend.
type proxy struct {
	ln     net.Listener
	header bool // send a PROXY protocol v1 header with the client's address

	mu      sync.Mutex
	current *backend
	changed chan struct{} // closed and replaced whenever current changes
}

type backend struct {
	addr string
	open sync.WaitGroup // connections, including ones being dialled
}

func newProxy(addr string, header bool) (*proxy, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	p := &proxy{ln: ln, header: header, changed: make(chan struct{})}
	go p.serve()
	return p, nil
}

func (p *proxy) serve() {
	for {
		c, err := p.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(50 * time.Millisecond) // e.g. out of file descriptors: try again shortly
			continue
		}
		go p.handle(c)
	}
}

// swap sends new connections to addr ("" for nowhere) and returns the old backend.
func (p *proxy) swap(addr string) *backend {
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.current
	p.current = nil
	if addr != "" {
		p.current = &backend{addr: addr}
	}
	close(p.changed)
	p.changed = make(chan struct{})
	return old
}

// acquire counts the connection while holding the lock, so draining cannot miss it.
func (p *proxy) acquire(deadline <-chan time.Time) *backend {
	for {
		p.mu.Lock()
		b, changed := p.current, p.changed
		if b != nil {
			b.open.Add(1)
		}
		p.mu.Unlock()
		if b != nil {
			return b
		}
		select {
		case <-changed:
		case <-deadline:
			return nil
		}
	}
}

// dial connects to the current backend. An app that has just died refuses connections before
// slipway notices, so it tries again: nothing has been read from the visitor yet.
func (p *proxy) dial() (*backend, net.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), waitForBackend)
	defer cancel()
	deadline := time.After(waitForBackend)
	for {
		b := p.acquire(deadline)
		if b == nil {
			return nil, nil
		}
		server, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", b.addr)
		if err == nil {
			return b, server
		}
		b.open.Done()
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (p *proxy) handle(client net.Conn) {
	defer client.Close()
	b, server := p.dial()
	if b == nil {
		return
	}
	defer b.open.Done()
	defer server.Close()
	if p.header {
		if _, err := io.WriteString(server, proxyHeader(client)); err != nil {
			return
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pipe(server, client) }()
	go func() {
		defer wg.Done()
		pipe(client, server)
		// The app is done answering; do not let an idle client hold the connection open.
		client.SetReadDeadline(time.Now().Add(10 * time.Second))
	}()
	wg.Wait()
}

// pipe passes on a half-close; if copying fails it tears down both sides.
func pipe(dst, src net.Conn) {
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		src.Close()
		return
	}
	dst.(*net.TCPConn).CloseWrite()
}

func proxyHeader(c net.Conn) string {
	src, dst := c.RemoteAddr().(*net.TCPAddr), c.LocalAddr().(*net.TCPAddr)
	if s, d := src.IP.To4(), dst.IP.To4(); s != nil && d != nil {
		return fmt.Sprintf("PROXY TCP4 %s %s %d %d\r\n", s, d, src.Port, dst.Port)
	}
	return fmt.Sprintf("PROXY TCP6 %s %s %d %d\r\n", src.IP, dst.IP, src.Port, dst.Port)
}

// drain waits until every connection to b has ended, or ctx is done.
func (b *backend) drain(ctx context.Context) {
	if b == nil {
		return
	}
	done := make(chan struct{})
	go func() { b.open.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// freePort finds an unused loopback port below the range that systems hand out to outgoing
// connections. A port from that range could be taken again before a slow app gets to open it,
// and a good release would be blamed.
func freePort() (int, error) {
	var err error
	for range 100 {
		port := 20000 + rand.IntN(10000)
		var ln net.Listener
		if ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			return port, ln.Close()
		}
	}
	return 0, fmt.Errorf("no free port: %w", err)
}
