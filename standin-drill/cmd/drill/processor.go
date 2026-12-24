package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

// Purchase is one tap of a card. Net fills in what the card network was told.
type Purchase struct {
	At     time.Duration
	Token  string
	TID    string
	Amount fast.Cents
}

type outcome struct {
	Purchase
	rid      string
	approved bool
	standIn  bool
	resent   bool
	latency  time.Duration
	sentAt   time.Duration
}

// Processor sends authorisations, resends them when the issuer is silent, then
// decides alone and queues an advice.
type Processor struct {
	link    *Link
	resends int
	limit   fast.Cents // largest purchase it may approve alone
	advices time.Duration
	exhaust int

	rid   atomic.Int64
	start time.Time

	mu       sync.Mutex
	listed   map[string]fast.Cents // balance the issuer last listed, per card
	queue    []*pending
	peak     int
	lost     int
	attempts int
	drained  time.Duration
	done     []outcome
}

type pending struct {
	msg   fast.Request
	tries int
}

func (p *Processor) nextRID() string { return strconv.FormatInt(p.rid.Add(1), 10) }

func (p *Processor) Purchase(ctx context.Context, b Purchase) {
	msg := fast.Request{MessageType: fast.Auth, Token: b.Token, TID: b.TID, RID: p.nextRID(), Amount: b.Amount}
	o := outcome{Purchase: b, rid: msg.RID, sentAt: time.Since(p.start)}
	began := time.Now()
	for i := 0; i <= p.resends; i++ {
		o.resent = i > 0
		res, err := p.link.Send(ctx, msg)
		if err != nil {
			continue
		}
		o.approved, o.latency = res.DE39 == fast.Approved, time.Since(began)
		p.list(b.Token, res)
		p.finish(o)
		p.link.Settle(msg.RID)
		return
	}
	o.standIn, o.latency = true, time.Since(began)
	p.mu.Lock()
	o.approved = b.Amount <= p.limit && p.listed[b.Token] >= b.Amount
	decision := fast.Declined
	if o.approved {
		decision = fast.Approved
		p.listed[b.Token] -= b.Amount
	}
	advice := msg
	advice.MessageType, advice.RID, advice.OriginalRID, advice.Decision = fast.Advice, p.nextRID(), msg.RID, decision
	p.queue = append(p.queue, &pending{msg: advice})
	p.peak = max(p.peak, len(p.queue))
	p.mu.Unlock()
	p.finish(o)
}

func (p *Processor) finish(o outcome) { p.mu.Lock(); p.done = append(p.done, o); p.mu.Unlock() }

func (p *Processor) list(token string, r *fast.Response) {
	if r.Shadow == nil || len(r.Shadow.Balances) == 0 {
		return
	}
	p.mu.Lock()
	p.listed[token] = r.Shadow.Balances[0].Available()
	p.mu.Unlock()
}

// Forward retries queued advices at a fixed interval until ctx ends.
func (p *Processor) Forward(ctx context.Context) {
	t := time.NewTicker(p.advices)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.forwardOnce(ctx)
		}
	}
}

func (p *Processor) forwardOnce(ctx context.Context) {
	p.mu.Lock()
	batch := slices.Clone(p.queue)
	p.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	gone := make([]bool, len(batch))
	var lost atomic.Int64
	for i, a := range batch {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			_, err := p.link.Send(ctx, a.msg)
			if !errors.Is(err, errRefused) { // the drill's own closed link is not the issuer's fault
				a.tries++
			}
			if err == nil {
				gone[i] = true
			} else if a.tries >= p.exhaust {
				gone[i] = true
				lost.Add(1)
			}
			if gone[i] {
				p.link.Settle(a.msg.OriginalRID)
			}
		}()
	}
	wg.Wait()
	remove := make(map[*pending]bool, len(batch))
	for i, a := range batch {
		if gone[i] {
			remove[a] = true
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queue = slices.DeleteFunc(p.queue, func(a *pending) bool { return remove[a] })
	p.lost += int(lost.Load())
	p.attempts += len(batch)
	if len(p.queue) == 0 {
		p.drained = time.Since(p.start)
	}
}

// abandon gives up on whatever is still queued, so held originals are released.
// Call it only after Forward has returned.
func (p *Processor) abandon() int {
	for _, a := range p.queue {
		p.link.Settle(a.msg.OriginalRID)
	}
	return len(p.queue)
}

func (p *Processor) waiting() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.queue) }
