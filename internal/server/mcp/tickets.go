// file: internal/server/mcp/tickets.go
// guid: ae28f362-9811-40b5-89de-87510173a210

package mcp

import (
	"crypto/rand"
	"sync"
	"time"
)

const ticketLife = 10 * time.Minute

// tickets keeps what a tool showed a person until another tool acts on it. It
// is memory only: a restart forgets them, and the person asks again.
type tickets[T any] struct {
	most int // per person; the oldest makes room

	mu  sync.Mutex
	all []ticket[T] // oldest first
}

type ticket[T any] struct {
	id, user string
	until    time.Time
	what     T
}

func (t *tickets[T]) put(user string, what T) (id string, until time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	mine, oldest := 0, -1
	kept := t.all[:0]
	for _, k := range t.all {
		if now.After(k.until) {
			continue
		}
		if k.user == user {
			if mine++; oldest < 0 {
				oldest = len(kept)
			}
		}
		kept = append(kept, k)
	}
	if mine >= t.most {
		kept = append(kept[:oldest], kept[oldest+1:]...)
	}
	k := ticket[T]{id: rand.Text(), user: user, until: now.Add(ticketLife), what: what}
	clear(t.all[len(kept):])
	t.all = append(kept, k)
	return k.id, k.until
}

// get returns a person's own ticket; use takes it away as well.
func (t *tickets[T]) get(user, id string, use bool) (what T, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, k := range t.all {
		if k.id == id && k.user == user && time.Now().Before(k.until) {
			if use {
				t.all = append(t.all[:i], t.all[i+1:]...)
			}
			return k.what, true
		}
	}
	return what, false
}

// allowance is a number of goes per minute for each person.
type allowance struct {
	most int
	mu   sync.Mutex
	used map[string][]time.Time
}

func (a *allowance) take(user string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var recent []time.Time
	for _, t := range a.used[user] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	ok := len(recent) < a.most
	if ok {
		recent = append(recent, now)
	}
	if a.used == nil {
		a.used = map[string][]time.Time{}
	}
	a.used[user] = recent
	return ok
}
