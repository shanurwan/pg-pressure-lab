package main

import (
	"encoding/json"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Fault is what the payout provider does to the affected advances.
type Fault int

const (
	None       Fault = iota
	LoseOnce         // pays, then drops the connection, first request only
	Down             // 503, nothing is paid, until Recover
	LoseReply        // pays, then drops the connection, until Recover
	SaveError        // 500 without paying, and saves that 500 under the key, until Recover
	KillWorker       // pays, then the worker is killed before it gets the reply
)

// Provider simulates a payout API. Its payout counts are the ground truth.
type Provider struct {
	mu       sync.Mutex
	fault    Fault
	seed     int64
	keys     map[string]int // key -> status of the first request that used it
	payouts  map[string]int
	requests map[string]int
	hit      map[string]bool // advances the fault reached
	kill     func()          // kills and restarts the worker
	srv      *httptest.Server
}

// maxKills limits how often one run kills the worker; every kill costs a restart.
const maxKills = 20

type payReq struct {
	Key string `json:"key"`
	Ref string `json:"ref"`
}

func NewProvider(f Fault, seed int64) *Provider {
	p := &Provider{fault: f, seed: seed, keys: map[string]int{}, payouts: map[string]int{}, requests: map[string]int{}, hit: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /payouts", p.pay)
	mux.HandleFunc("GET /payouts/{ref}", p.lookup)
	p.srv = httptest.NewServer(mux)
	return p
}

// affected picks about one advance in five, the same ones for every worker.
func affected(ref string, seed int64) bool {
	h := fnv.New64a()
	_ = json.NewEncoder(h).Encode([]any{ref, seed})
	return h.Sum64()%5 == 0
}

func drop(w http.ResponseWriter) {
	c, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		c.Close()
	}
}

func (p *Provider) pay(w http.ResponseWriter, r *http.Request) {
	var q payReq
	if json.NewDecoder(r.Body).Decode(&q) != nil {
		w.WriteHeader(400)
		return
	}
	time.Sleep(10 * time.Millisecond)
	p.mu.Lock()
	hit := affected(q.Ref, p.seed) && p.fault != None
	if p.fault == KillWorker && len(p.hit) >= maxKills {
		hit = false
	}
	if hit {
		p.hit[q.Ref] = true
	}
	if hit && p.fault == Down {
		p.mu.Unlock()
		w.WriteHeader(503)
		return
	}
	p.requests[q.Ref]++
	if p.keys[q.Key] == 0 {
		if hit && p.fault == SaveError {
			p.keys[q.Key] = 500
		} else {
			p.keys[q.Key] = 200
			p.payouts[q.Ref]++
		}
	}
	status := p.keys[q.Key]
	first := p.requests[q.Ref] == 1
	kill := hit && p.fault == KillWorker && first
	lose := hit && (p.fault == LoseReply || p.fault == LoseOnce && first)
	p.mu.Unlock()
	if status != 200 {
		w.WriteHeader(status)
		return
	}
	if kill {
		p.kill()
	}
	if lose || kill {
		drop(w)
	}
}

func (p *Provider) lookup(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	p.mu.Lock()
	defer p.mu.Unlock()
	if affected(ref, p.seed) && (p.fault == Down || p.fault == LoseReply) {
		w.WriteHeader(503)
		return
	}
	if p.payouts[ref] == 0 {
		w.WriteHeader(404)
	}
}

func (p *Provider) Recover()    { p.mu.Lock(); p.fault = None; p.mu.Unlock() }
func (p *Provider) ExpireKeys() { p.mu.Lock(); p.keys = map[string]int{}; p.mu.Unlock() }
func (p *Provider) Hits() int   { p.mu.Lock(); defer p.mu.Unlock(); return len(p.hit) }
func (p *Provider) Paid(ref string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.payouts[ref]
}
