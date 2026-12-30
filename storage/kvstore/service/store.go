package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// op is the operation a write performs.
type op string

const (
	opUpsert op = "upsert"
	opUpdate op = "update"
	opDelete op = "delete"
)

// entry is what a stored key holds: its value and the metadata the caller sees.
type entry struct {
	Value []byte
	// Version starts at 1 and goes up one for each write applied to the key.
	Version uint64
}

// write is one write the DON agrees on. It is the wire format of the reporting plugin's observations, outcomes and
// reports.
type write struct {
	// RequestID is the execution's request the write came from, which is unique for each call.
	RequestID string
	Op        op
	Key       []byte
	Value     []byte
	// IfMatchVersion is the version the key must have for the write to apply. 0 ignores the version.
	IfMatchVersion uint64
}

// marshalWrites is the deterministic serialisation of writes, which is what a round observes, agrees on and reports.
func marshalWrites(ws []write) ([]byte, error) {
	sorted := slices.Clone(ws)
	slices.SortFunc(sorted, func(a, b write) int { return strings.Compare(a.RequestID, b.RequestID) })
	return json.Marshal(sorted)
}

func unmarshalWrites(b []byte) ([]write, error) {
	var ws []write
	if err := json.Unmarshal(b, &ws); err != nil {
		return nil, fmt.Errorf("failed to unmarshal writes: %w", err)
	}

	for _, w := range ws {
		switch w.Op {
		case opUpsert, opUpdate, opDelete:
		default:
			return nil, fmt.Errorf("unknown operation %q", w.Op)
		}
	}

	return ws, nil
}

// store is the kvstore's in-memory key value store.
type store struct {
	mu sync.Mutex
	m  map[string]entry
}

func newStore() *store {
	return &store{m: map[string]entry{}}
}

// get returns the key's entry and whether it is stored.
func (s *store) get(key []byte) (entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[string(key)]
	return e, ok
}

// apply applies w to the store. Every node applies the same writes its reports carry, so their stores stay the same.
func (s *store) apply(w write) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := string(w.Key)
	e, ok := s.m[key]
	if w.IfMatchVersion != 0 && (!ok || e.Version != w.IfMatchVersion) {
		have := uint64(0)
		if ok {
			have = e.Version
		}

		return fmt.Errorf("version mismatch for key %q: have version %d, ifMatch version %d", w.Key, have, w.IfMatchVersion)
	}

	switch w.Op {
	case opUpsert:
		s.m[key] = entry{Value: w.Value, Version: e.Version + 1}
	case opUpdate:
		if !ok {
			return fmt.Errorf("key %q is not stored", w.Key)
		}

		e.Value = w.Value
		e.Version = e.Version + 1
		s.m[key] = e
	case opDelete:
		if !ok {
			return fmt.Errorf("key %q is not stored", w.Key)
		}

		delete(s.m, key)
	}

	return nil
}

// pendingWrite is a write whose caller waits for the DON to apply it.
type pendingWrite struct {
	w write
	// response receives the error the write failed with, or nil, exactly once.
	response chan error
}

// pending is the writes waiting for a report that applies them. It is safe for the calls of the capability, the
// reporting plugin and the transmitter, which run concurrently.
type pending struct {
	mu sync.Mutex
	m  map[string]*pendingWrite
}

func newPending() *pending {
	return &pending{m: map[string]*pendingWrite{}}
}

// add starts waiting for w. If w is already waiting, add returns its existing wait, so one request is applied once.
func (p *pending) add(w write) *pendingWrite {
	p.mu.Lock()
	defer p.mu.Unlock()

	if pw, ok := p.m[w.RequestID]; ok {
		return pw
	}

	pw := &pendingWrite{w: w, response: make(chan error, 1)}
	p.m[w.RequestID] = pw

	return pw
}

// all is the writes waiting, in no particular order.
func (p *pending) all() []write {
	p.mu.Lock()
	defer p.mu.Unlock()

	ws := make([]write, 0, len(p.m))
	for _, pw := range p.m {
		ws = append(ws, pw.w)
	}

	return ws
}

// take removes w's wait, reporting whether it was still waiting. Only the call that takes a wait resolves or
// abandons it, so a write that a report carries is applied once.
func (p *pending) take(requestID string) (*pendingWrite, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	pw, ok := p.m[requestID]
	if ok {
		delete(p.m, requestID)
	}

	return pw, ok
}
