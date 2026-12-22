package service

import (
	"context"
	"sync"
)

type request struct {
	ID     string
	Upsert bool
	Key    string
	Value  []byte
}

type response struct {
	ID    string
	Value []byte
	Found bool
}

// pendingRequests are the requests that wait for a round of the plugin to answer them.
type pendingRequests struct {
	mu   sync.Mutex
	byID map[string]pendingRequest
}

type pendingRequest struct {
	request
	done chan response
}

func newPendingRequests() *pendingRequests {
	return &pendingRequests{byID: map[string]pendingRequest{}}
}

// do blocks until the plugin answers r or ctx is done.
func (p *pendingRequests) do(ctx context.Context, r request) (response, error) {
	done := make(chan response, 1)
	p.mu.Lock()
	p.byID[r.ID] = pendingRequest{request: r, done: done}
	p.mu.Unlock()

	select {
	case resp := <-done:
		return resp, nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.byID, r.ID)
		p.mu.Unlock()
		return response{}, ctx.Err()
	}
}

func (p *pendingRequests) all() []request {
	p.mu.Lock()
	defer p.mu.Unlock()
	requests := make([]request, 0, len(p.byID))
	for _, r := range p.byID {
		requests = append(requests, r.request)
	}
	return requests
}

func (p *pendingRequests) answer(responses []response) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, resp := range responses {
		if r, ok := p.byID[resp.ID]; ok {
			r.done <- resp
			delete(p.byID, resp.ID)
		}
	}
}
