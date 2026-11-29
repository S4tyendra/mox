package smtplive

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestEvents(t *testing.T) {
	_, last := Events(context.Background(), 0, 0)

	// Waiter gets woken up by a new event.
	done := make(chan []Event)
	go func() {
		l, _ := Events(context.Background(), last, 5*time.Second)
		done <- l
	}()
	time.Sleep(50 * time.Millisecond)
	tr := Open(1, false, net.ParseIP("192.0.2.1"), net.ParseIP("198.51.100.1"))
	l := <-done
	if len(l) != 1 || l[0].Kind != "open" || l[0].Conn.Cid != 1 {
		t.Fatalf("got %#v", l)
	}

	tr.Update(func(c *Conn) { c.MailFrom = "a@b.example"; c.Rcpts = append(c.Rcpts, "x@y.example") })
	tr.Close("")
	l, _ = Events(context.Background(), l[0].ID, 0)
	if len(l) != 2 || l[0].Kind != "update" || l[1].Kind != "close" || l[1].Conn.End.IsZero() || len(l[1].Conn.Rcpts) != 1 {
		t.Fatalf("got %#v", l)
	}

	// Ring buffer is bounded.
	for i := 0; i < keep+10; i++ {
		publish("open", Conn{Cid: int64(i)})
	}
	if l, _ := Events(context.Background(), 0, 0); len(l) != keep {
		t.Fatalf("got %d events, expected %d", len(l), keep)
	}

	var nilTracker *Tracker
	nilTracker.Update(func(c *Conn) {})
	nilTracker.Close("")
}

func TestCountry(t *testing.T) {
	geo.Lock()
	geo.v4 = []range4{{0x01000000, 0x010000ff, [2]byte{'A', 'U'}}, {0x08080800, 0x08080808, [2]byte{'U', 'S'}}}
	geo.v6 = []range6{{0x2a01040000000000, 0x2a0104ffffffffff, [2]byte{'D', 'E'}}}
	geo.Unlock()
	for ip, exp := range map[string]string{
		"1.0.0.1":               "AU",
		"1.0.0.0":               "AU",
		"8.8.8.8":               "US",
		"8.8.8.9":               "",
		"10.0.0.1":              "",
		"2a01:4f8:1c19:fb77::1": "DE",
		"2a02::1":               "",
	} {
		if got := Country(net.ParseIP(ip)); got != exp {
			t.Errorf("%s: got %q, expected %q", ip, got, exp)
		}
	}
}
