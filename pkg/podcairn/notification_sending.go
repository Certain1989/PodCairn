package podcairn

import (
	"context"
	"database/sql"
	"slices"
	"sync"
)

// sendingMessage is the record of the one message that is being sent: what was
// seen of its problem since then, and whether the receiver is still the same.
// What a problem was meanwhile can't be told from its state afterwards. After a
// restart, whether the message arrived is unknown anyway.
type sendingMessage struct {
	looking   catalogueAdmission // held from the save of a look until it is noted here; taken before the catalogue
	mu        sync.Mutex
	scope     string
	rule      string
	revisions []string // of the settings; empty while nothing is sent
	receiver  notificationDestination
	ended     bool
	aside     bool // paused or acknowledged since; what comes after that is a problem of its own
}

func (m *sendingMessage) begin(v notificationIncident, receiver notificationDestination) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scope, m.rule, m.revisions, m.ended, m.aside = v.scope, v.rule, []string{v.revision}, false, false
	m.receiver = receiver
}

func (m *sendingMessage) end() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revisions = nil
}

// observed is told every state that is seen, also by a look that changes nothing.
func (m *sendingMessage) observed(scope, rule, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.revisions) == 0 || m.scope != scope || m.rule != rule {
		return
	}
	switch state {
	case "suppressed":
		m.aside = true
	case "healthy":
		m.ended = true
	}
}

// carried notes settings that keep what the receiver was told. If their save
// fails after all, the former revision still counts, and only that one is found.
func (m *sendingMessage) carried(from, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(m.revisions, from) {
		m.revisions = append(m.revisions, to)
	}
}

// outcome reports whether an attempt under one revision counts for another, and
// whether its problem ended or was set aside meanwhile.
func (m *sendingMessage) outcome(attempt, now string) (same, ended, aside bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	same = attempt == now || slices.Contains(m.revisions, attempt) && slices.Contains(m.revisions, now)
	return same, m.ended, m.aside
}

// sentTo reports whether the message went to this receiver, whatever else was
// changed in the settings or was switched off and on again.
func (m *sendingMessage) sentTo(d notificationDestination) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.revisions) > 0 && sameReceiver(m.receiver, d)
}

// writeLook saves a look at the problems. What it saw counts for the message that
// is being sent once it is saved, and before the message is finished.
func (c *catalogue) writeLook(ctx context.Context, look func(*sql.Tx, notificationSettings) error) error {
	if !c.lockFor(ctx, &c.sending.looking) {
		return errWriterBusy
	}
	defer c.sending.looking.Unlock()
	var seen [][3]string
	e := c.write(ctx, func(tx *sql.Tx) error {
		s, e := readNotificationSettings(ctx, tx)
		if e != nil {
			return e
		}
		note := func(scope, rule, state string) { seen = append(seen, [3]string{scope, rule, state}) }
		s.observed = &note
		return look(tx, s)
	})
	if e == nil {
		for _, v := range seen {
			c.sending.observed(v[0], v[1], v[2])
		}
	}
	return e
}
