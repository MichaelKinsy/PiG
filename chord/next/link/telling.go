package link

import "sync"

// Ports packages/chord/src/link/telling.ts (ERNDL-1309). A link that tells who closed it: this side (`Close`: a
// heartbeat, a protocol error, a shutdown) or the peer's (the inner link's close: the peer exited, or dropped its
// channel and may live on), and closes without telling (`End`) when something else tells already (a child process's
// exit).

// TellingLinkEvents is what a TellingLink tells, once, whichever side closes it first.
type TellingLinkEvents struct {
	// LinkLost is called when this side closed it (Close) while the peer may live.
	LinkLost func()
	// LinkClosed is called when the peer's side closed it (it exits, or closed its channel and may live on).
	LinkClosed func()
}

// TellingLink wraps inner and tells events once who closed it first; the one listener its user sets (OnClose, a
// host's) runs either way, also when set after the close. Once closed it keeps neither events nor listener.
type TellingLink struct {
	inner Link

	mu       sync.Mutex
	events   *TellingLinkEvents
	listener func()
	closed   bool
	// muted suppresses telling callbacks (LinkLost/LinkClosed) while leaving inner open until End/Close (Go-only
	// helper used by WorkerProcess between process exit detection and channel drain release).
	muted bool
}

var _ Link = (*TellingLink)(nil)

// NewTellingLink returns a TellingLink wrapping inner and reporting close origin to events.
func NewTellingLink(inner Link, events TellingLinkEvents) *TellingLink {
	ev := events
	l := &TellingLink{inner: inner, events: &ev}
	inner.OnClose(func() {
		// Taken before anyone is told: a listener that closes or ends this link meets it closed and clear.
		l.mu.Lock()
		events := l.events
		listener := l.listener
		muted := l.muted
		l.closed = true
		l.events = nil
		l.listener = nil
		l.mu.Unlock()
		if listener != nil {
			listener()
		}
		if !muted && events != nil && events.LinkClosed != nil {
			events.LinkClosed()
		}
	})
	return l
}

// Send forwards message to the inner link.
func (l *TellingLink) Send(message []byte) { l.inner.Send(message) }

// OnMessage registers listener on the inner link.
func (l *TellingLink) OnMessage(listener func(message []byte)) { l.inner.OnMessage(listener) }

// Close closes the link from this side and reports LinkLost once (unless already closed/ended/muted).
func (l *TellingLink) Close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	events := l.events
	muted := l.muted
	l.closed = true
	l.events = nil
	l.mu.Unlock()
	if !muted && events != nil && events.LinkLost != nil {
		events.LinkLost()
	}
	l.inner.Close()
}

// End closes the link without telling: something else tells why it ended (its child process's exit).
func (l *TellingLink) End() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.events = nil
	l.mu.Unlock()
	l.inner.Close()
}

// Mute suppresses future LinkLost/LinkClosed reports without closing the inner link yet (the caller's End closes it).
func (l *TellingLink) Mute() {
	l.mu.Lock()
	l.muted = true
	l.events = nil
	l.mu.Unlock()
}

// OnClose registers the user's one close listener, calling it immediately if already closed.
func (l *TellingLink) OnClose(listener func()) {
	if listener == nil {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		listener()
		return
	}
	l.listener = listener
	l.mu.Unlock()
}
