//go:build slowlink

// A line of a given round trip and bandwidth that every connection through it shares, for the measurements that run with
// -tags slowlink. It is in no build of the plugin.
package sshrunner

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// piece is a piece of a stream with the time at which the link delivers it.
type piece struct {
	b  []byte
	at time.Time
}

// direction is one direction of the link: a rate and a one-way delay. All connections through the link share it, as all
// work of a cluster shares one line.
type direction struct {
	mu   sync.Mutex
	next time.Time
	bps  float64
	lat  time.Duration
	// Bytes counts the bytes that went into the link.
	bytes atomic.Int64
}

func (d *direction) schedule(n int) time.Time {
	d.bytes.Add(int64(n))
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if d.next.Before(now) {
		d.next = now
	}
	d.next = d.next.Add(time.Duration(float64(n) / d.bps * float64(time.Second)))
	return d.next.Add(d.lat)
}

// Link is a line with a round trip, a rate in each direction, and a buffer for each connection and direction.
type Link struct {
	up, down *direction
	rtt      time.Duration
	buf      int

	mu    sync.Mutex
	lns   []net.Listener
	conns []net.Conn
	wg    sync.WaitGroup
}

// New makes a link with a round trip, a rate in Mbit/s for each direction, and a buffer in bytes. 800 ms, 0.9 Mbit/s and
// 512 KiB is the slowest link that the plugin promises to serve.
func newLine(rtt time.Duration, mbit float64, buf int) *Link {
	bps := mbit * 1e6 / 8
	return &Link{up: &direction{bps: bps, lat: rtt / 2}, down: &direction{bps: bps, lat: rtt / 2}, rtt: rtt, buf: buf}
}

// Bytes is what has gone into the link, towards the target and back.
func (l *Link) Bytes() (up, down int64) { return l.up.bytes.Load(), l.down.bytes.Load() }

// Proxy listens on a local port and forwards each connection to target through the link. It returns the address to dial.
func (l *Link) Proxy(target string) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	l.lns = append(l.lns, ln)
	l.mu.Unlock()
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.wg.Add(1)
			go func() {
				defer l.wg.Done()
				l.handle(c, target)
			}()
		}
	}()
	return ln.Addr().String(), nil
}

// Close ends every listener and connection and waits for the goroutines of the link.
func (l *Link) Close() {
	l.mu.Lock()
	for _, ln := range l.lns {
		_ = ln.Close()
	}
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.mu.Unlock()
	l.wg.Wait()
}

func (l *Link) handle(c net.Conn, target string) {
	t, err := net.Dial("tcp", target)
	if err != nil {
		_ = c.Close()
		return
	}
	l.mu.Lock()
	l.conns = append(l.conns, c, t)
	l.mu.Unlock()
	start := time.Now().Add(l.rtt) // the handshake takes one round trip
	var once sync.Once
	closeBoth := func() { once.Do(func() { _ = c.Close(); _ = t.Close() }) }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); l.pipe(c, t, l.up, start, closeBoth) }()
	go func() { defer wg.Done(); l.pipe(t, c, l.down, start, closeBoth) }()
	wg.Wait()
}

// pipe copies one direction through the link. Each piece is stamped with its arrival time and a second goroutine delivers it
// then; the bytes held between are bounded by the buffer, so a sender that fills it waits, as on a real link.
func (l *Link) pipe(src, dst net.Conn, d *direction, start time.Time, closeBoth func()) {
	defer closeBoth()
	ch := make(chan piece, 4096)
	room := make(chan struct{}, l.buf/1460+1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closeBoth()
		for p := range ch {
			time.Sleep(time.Until(p.at))
			_, err := dst.Write(p.b)
			<-room
			if err != nil {
				for range ch {
					<-room
				}
				return
			}
		}
	}()
	buf := make([]byte, 1460)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			room <- struct{}{}
			at := d.schedule(n)
			if at.Before(start) {
				at = start.Add(d.lat)
			}
			ch <- piece{append([]byte(nil), buf[:n]...), at}
		}
		if err != nil {
			close(ch)
			<-done
			return
		}
	}
}
