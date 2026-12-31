package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStreamsDuringUpdate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		drain time.Duration
		whole bool
	}{{10 * time.Second, true}, {300 * time.Millisecond, false}} {
		f := setup(t)
		f.service("1", "")
		f.start(f.config(Config{Drain: dur(c.drain)}), nil)
		f.serves("1")
		got := make(chan int, 1)
		go func() {
			resp, err := http.Get("http://" + f.addr + "/stream")
			if err != nil {
				got <- -1
				return
			}
			defer resp.Body.Close()
			n := 0
			for s := bufio.NewScanner(resp.Body); s.Scan(); n++ {
			}
			got <- n
		}()
		time.Sleep(150 * time.Millisecond)
		f.service("2", "")
		f.serves("2")
		if n := <-got; (n == 40) != c.whole {
			t.Errorf("drain %s: the client got %d of 40 lines", c.drain, n)
		}
	}
}

func TestTwoAddresses(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.service("1", "")
	port, _ := freePort()
	admin := fmt.Sprintf("127.0.0.1:%d", port)
	f.start(f.config(Config{Listen: map[string]string{"PORT": f.addr, "ADMIN_PORT": admin}}), nil)
	f.serves("1")
	ask := func() string {
		resp, err := http.Get("http://" + admin)
		if err != nil {
			return err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := ask(); got != "admin 1" {
		t.Errorf("second address: %s", got)
	}
	f.service("2", "")
	f.serves("2")
	f.eventually("second address updated", func() bool { http.DefaultClient.CloseIdleConnections(); return ask() == "admin 2" })
}

// echo is an app that sends back what it gets.
func echo(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func TestIPv6Visitors(t *testing.T) {
	t.Parallel()
	for listen, dial := range map[string][]string{"[::1]:0": {"[::1]"}, ":0": {"[::1]", "127.0.0.1"}} {
		p, err := newProxy(listen, true)
		if err != nil {
			t.Fatal(err)
		}
		defer p.ln.Close()
		p.swap(echo(t), nil)
		_, port, _ := net.SplitHostPort(p.ln.Addr().String())
		for _, host := range dial {
			c, err := net.Dial("tcp", host+":"+port)
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(c, "hello")
			c.(*net.TCPConn).CloseWrite()
			b, _ := io.ReadAll(c)
			_, own, _ := net.SplitHostPort(c.LocalAddr().String())
			want := fmt.Sprintf("PROXY TCP6 ::1 ::1 %s %s\r\nhello", own, port)
			if host != "[::1]" {
				want = fmt.Sprintf("PROXY TCP4 127.0.0.1 127.0.0.1 %s %s\r\nhello", own, port)
			}
			if string(b) != want {
				t.Errorf("%s through %s: got %q want %q", host, listen, b, want)
			}
		}
	}
}

// Not parallel: it counts the goroutines of the whole process.
func TestNothingLeaks(t *testing.T) {
	p, err := newProxy("127.0.0.1:0", false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.ln.Close()
	addr := echo(t)
	before := runtime.NumGoroutine()
	for range 5 {
		old := p.swap(addr, nil)
		for range 100 {
			c, err := net.Dial("tcp", p.ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(c, "x")
			c.Read(make([]byte, 1))
			c.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		old.drain(ctx)
		if ctx.Err() != nil {
			t.Error("closed connections still count as open")
		}
		cancel()
	}
	for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before+2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines before, %d after:\n%s", before, runtime.NumGoroutine(), strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n")[1])
		}
	}
}
