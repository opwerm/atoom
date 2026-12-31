package socket_test

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"atoom.id/socket"
)

// How the connections of several addresses get from the line to the places.

// handshakes counts how many of ten handshakes from ip succeed, each within patience.
func (n network) handshakes(t *testing.T, ip string, patience time.Duration) (ok int) {
	t.Helper()
	for range 10 {
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		d := tls.Dialer{NetDialer: &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}},
			Config: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: poolOf(t, n.ca), NextProtos: []string{"http/1.1"}, ServerName: "127.0.0.1"}}
		c, err := d.DialContext(ctx, "tcp", n.addr)
		cancel()
		if err == nil {
			ok++
			_ = c.Close()
		}
	}
	return ok
}

// Four places, a quarter of the default time of a place. The test depends on time: a place is free every 125 ms or so here, and a
// handshake has 3 s; taken in the order of arrival, the line of 32 would make it wait 4 s.
func TestEveryAddressGetsATurn(t *testing.T) {
	// Cleanup, not defer: the old values come back after the server has stopped.
	t.Cleanup(socket.SetPlaceLimits(500*time.Millisecond, time.Second))
	n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 4, AcceptTimeout: time.Minute})
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	for range 60 {
		wg.Go(func() {
			d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("127.0.0.2")}}
			for ctx.Err() == nil {
				c, err := d.DialContext(ctx, "tcp", n.addr)
				if err != nil {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				end := context.AfterFunc(ctx, func() { _ = c.Close() })
				_, _ = c.Read(make([]byte, 1)) // silent until the server closes it
				end()
				_ = c.Close()
			}
		})
	}
	time.Sleep(time.Second)
	if ok := n.handshakes(t, "127.0.0.3", 3*time.Second); ok != 10 {
		t.Errorf("%d of 10 handshakes of another address succeed", ok)
	}
}

// Two places, so a line of sixteen; no time passes for any of them.
func TestAFullLineIsSharedBetweenAddresses(t *testing.T) {
	t.Cleanup(socket.SetPlaceLimits(time.Hour, time.Minute))
	n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 2, AcceptTimeout: -1})
	dial := func(ip string) net.Conn {
		c := n.from(t, ip)
		time.Sleep(20 * time.Millisecond) // in the order of the dials
		return c
	}
	var many []net.Conn
	for range 2 + 16 {
		many = append(many, dial("127.0.0.2"))
	}
	// One more of the address with the most: it is the newest, and it goes.
	if !closedWithin(dial("127.0.0.2"), 10*time.Second) {
		t.Fatal("a connection over the length of the line was kept")
	}
	// One of another address: the newest of the address with the most goes.
	other := dial("127.0.0.3")
	if !closedWithin(many[17], 10*time.Second) {
		t.Error("the newest of the address with the most was kept")
	}
	for i, c := range many[:17] {
		if closedWithin(c, time.Millisecond) {
			t.Errorf("connection %d was closed", i)
		}
	}
	// A place is freed: it goes to the address that holds none, although its connection came last.
	_ = many[0].Close()
	_ = other.SetDeadline(time.Now().Add(10 * time.Second))
	n.secured(t, other, "h2")
}

// The descriptors of the line are given back.
func TestTheLineLeavesNoDescriptorOpen(t *testing.T) {
	open := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := open()
	t.Run("server", func(t *testing.T) {
		n := serveTLS(t, socket.TLSConfig{MaxUnaccepted: 1, AcceptTimeout: -1})
		for range 12 {
			n.from(t, "127.0.0.2")
		}
		time.Sleep(200 * time.Millisecond)
	})
	for end := time.Now().Add(10 * time.Second); open() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d descriptors open, %d before", open(), before)
		}
	}
}
