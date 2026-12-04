package tunnel

import (
	"sync"
	"time"
)

// portHold is how long a tunnel port that was freed is kept out of use. A client whose tunnel
// was removed keeps dialing its old port for a few seconds before it opens a new tunnel; if
// the port went to another tunnel at once, those sockets would join the wrong tunnel and
// answer its visitors.
const portHold = 5 * time.Minute

// maxPortTries limits how many listeners Listen opens to find a port that is not held.
const maxPortTries = 10

// portFilter decides which ports a tunnel may get; portQuarantine is the real one.
type portFilter interface {
	held(port int) bool
	release(port int)
}

// portQuarantine remembers the tunnel ports that were freed recently.
type portQuarantine struct {
	hold time.Duration
	now  func() time.Time

	mu    sync.Mutex
	freed map[int]time.Time
}

func newPortQuarantine(hold time.Duration) *portQuarantine {
	return &portQuarantine{hold: hold, now: time.Now, freed: make(map[int]time.Time)}
}

// release records that port was freed just now.
func (q *portQuarantine) release(port int) {
	if q == nil || port == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for p, t := range q.freed {
		if now.Sub(t) >= q.hold {
			delete(q.freed, p)
		}
	}
	q.freed[port] = now
}

// held reports whether port was freed less than the hold time ago.
func (q *portQuarantine) held(port int) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.freed[port]
	return ok && q.now().Sub(t) < q.hold
}
