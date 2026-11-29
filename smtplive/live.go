// Package smtplive keeps an in-memory feed of recent SMTP connections, for the
// live connection map in the admin interface.
package smtplive

import (
	"context"
	"net"
	"sync"
	"time"
)

// Conn is a snapshot of an SMTP connection.
type Conn struct {
	Cid          int64
	Start        time.Time
	End          time.Time // Zero while connection is open.
	Submission   bool
	RemoteIP     string
	LocalIP      string
	Country      string // ISO 3166 alpha-2, empty if unknown/private.
	LocalCountry string
	Hello        string
	TLS          bool
	Username     string
	MailFrom     string
	Rcpts        []string
	Delivered    int    // Successful DATA transactions.
	Rejected     int    // Number of 4xx/5xx responses.
	LastCmd      string // Last command with a response.
	LastCode     int
	LastError    string // Last 4xx/5xx response.
	SPF          string
	DKIM         string
	DMARC        string
	IPRev        string
	CloseError   string // Reason the connection ended abnormally, if any.
}

// Event is a change to a connection.
type Event struct {
	ID   int64
	Kind string // "open", "update", "close".
	Conn Conn
}

const keep = 1000

var hub = struct {
	sync.Mutex
	events []Event
	nextID int64
	wait   chan struct{} // Closed and replaced on new events.
}{
	nextID: 1,
	wait:   make(chan struct{}),
}

func publish(kind string, c Conn) {
	hub.Lock()
	defer hub.Unlock()
	c.Rcpts = append([]string(nil), c.Rcpts...)
	hub.events = append(hub.events, Event{hub.nextID, kind, c})
	hub.nextID++
	if len(hub.events) > keep {
		hub.events = append([]Event(nil), hub.events[len(hub.events)-keep:]...)
	}
	close(hub.wait)
	hub.wait = make(chan struct{})
}

// Tracker is used by a single SMTP connection goroutine.
type Tracker struct {
	c Conn
}

// Open registers a new connection.
func Open(cid int64, submission bool, remoteIP, localIP net.IP) *Tracker {
	enableIfPresent()
	t := &Tracker{c: Conn{
		Cid:          cid,
		Start:        time.Now(),
		Submission:   submission,
		RemoteIP:     remoteIP.String(),
		LocalIP:      localIP.String(),
		Country:      Country(remoteIP),
		LocalCountry: Country(localIP),
	}}
	publish("open", t.c)
	return t
}

// Update calls fn to modify the connection and publishes the change.
func (t *Tracker) Update(fn func(c *Conn)) {
	if t == nil {
		return
	}
	fn(&t.c)
	publish("update", t.c)
}

// Set modifies the connection without publishing, for fields that will be sent
// with the next update.
func (t *Tracker) Set(fn func(c *Conn)) {
	if t == nil {
		return
	}
	fn(&t.c)
}

// Close marks the connection as ended.
func (t *Tracker) Close(closeErr string) {
	if t == nil {
		return
	}
	t.c.End = time.Now()
	t.c.CloseError = closeErr
	publish("close", t.c)
}

// Events returns events after id. If none are available, it waits until ctx is
// done or wait elapses. The second return value is the latest event ID, to pass
// in the next call.
func Events(ctx context.Context, after int64, wait time.Duration) ([]Event, int64) {
	for {
		hub.Lock()
		var l []Event
		for i := len(hub.events) - 1; i >= 0 && hub.events[i].ID > after; i-- {
			l = append(l, hub.events[i])
		}
		last := hub.nextID - 1
		ch := hub.wait
		hub.Unlock()
		if len(l) > 0 || wait <= 0 {
			// Return in chronological order.
			for i, j := 0, len(l)-1; i < j; i, j = i+1, j-1 {
				l[i], l[j] = l[j], l[i]
			}
			return l, last
		}
		timer := time.NewTimer(wait)
		select {
		case <-ch:
			timer.Stop()
			wait = time.Millisecond // Return quickly after the next round.
			// Small delay so bursts of events are combined.
			time.Sleep(150 * time.Millisecond)
		case <-timer.C:
			return nil, last
		case <-ctx.Done():
			timer.Stop()
			return nil, last
		}
	}
}
