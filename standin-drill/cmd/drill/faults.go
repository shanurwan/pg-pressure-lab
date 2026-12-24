package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

// Fault is what goes wrong between the processor and the issuer during the window.
type Fault string

const (
	NoFault Fault = "none"
	// Refuse: nothing reaches the issuer.
	Refuse Fault = "refuse"
	// LoseReplies: the issuer handles authorisations, but its answers never arrive.
	LoseReplies Fault = "lose-replies"
	// DeliverLate: authorisations wait in a queue in front of the issuer. Each is
	// handled after the window ends and after the advice about it was accepted.
	DeliverLate Fault = "deliver-late"
)

var (
	errTimeout = errors.New("no answer in time")
	errRefused = errors.New("connection refused")
)

// Link carries messages to the issuer and applies the fault while the window is open.
type Link struct {
	url     string
	hc      *http.Client
	timeout time.Duration

	mu      sync.Mutex
	fault   Fault
	release chan struct{} // closed when the window ends

	loseFirstAdviceReply bool
	adviceTries          sync.Map // RID -> struct{}

	settled sync.Map // authorisation RID -> chan closed once its purchase is settled
	unheard sync.Map // authorisation RID -> DE39 of the first answer nobody read

	late      sync.WaitGroup // deliveries the processor has stopped waiting for
	lateError atomic.Int64
}

func NewLink(url string, timeout time.Duration) *Link {
	return &Link{url: url, timeout: timeout, fault: NoFault, release: make(chan struct{}),
		hc: &http.Client{Transport: &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 512, IdleConnTimeout: 30 * time.Second}}}
}

func (l *Link) Break(f Fault) { l.mu.Lock(); l.fault = f; l.mu.Unlock() }

func (l *Link) Restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fault = NoFault
	close(l.release)
}

func (l *Link) state() (Fault, chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fault, l.release
}

// Send delivers one message and waits up to the timeout for the answer.
func (l *Link) Send(ctx context.Context, m fast.Request) (*fast.Response, error) {
	fault, release := l.state()
	switch {
	case fault == Refuse:
		return nil, errRefused
	case m.MessageType == fast.Auth && fault == LoseReplies:
		l.deliverUnheard(ctx, m)
		return nil, l.wait(ctx)
	case m.MessageType == fast.Auth && (fault == DeliverLate || l.held(m.RID)):
		l.deliverUnheard(ctx, m, release, l.settledChan(m.RID))
		return nil, l.wait(ctx)
	case m.MessageType == fast.Advice && l.loseFirstAdviceReply:
		if _, again := l.adviceTries.LoadOrStore(m.RID, struct{}{}); !again {
			if _, err := l.post(ctx, m, l.timeout); err != nil {
				return nil, err
			}
			return nil, errTimeout
		}
	}
	return l.post(ctx, m, l.timeout)
}

func (l *Link) settledChan(rid string) chan struct{} {
	c, _ := l.settled.LoadOrStore(rid, make(chan struct{}))
	return c.(chan struct{})
}

// held reports whether an earlier copy of this authorisation is waiting in the
// queue. Resends join it there, even after the window has ended.
func (l *Link) held(rid string) bool { _, ok := l.settled.Load(rid); return ok }

// Settle says the purchase behind an authorisation is finished: answered live, or
// its advice accepted. Call it once per authorisation.
func (l *Link) Settle(rid string) { close(l.settledChan(rid)) }

// deliverUnheard hands the message to the issuer once every channel in after has
// closed. The processor never sees the answer; the drill keeps the first one.
func (l *Link) deliverUnheard(ctx context.Context, m fast.Request, after ...chan struct{}) {
	l.late.Add(1)
	go func() {
		defer l.late.Done()
		for _, c := range after {
			select {
			case <-c:
			case <-ctx.Done():
				return
			}
		}
		res, err := l.post(ctx, m, 30*time.Second)
		if err != nil {
			l.lateError.Add(1)
			return
		}
		l.unheard.LoadOrStore(m.RID, res.DE39)
	}()
}

func (l *Link) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(l.timeout):
		return errTimeout
	}
}

func (l *Link) post(ctx context.Context, m fast.Request, timeout time.Duration) (*fast.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out fast.Response
	if err := call(ctx, l.hc, http.MethodPost, l.url+"/fast", m, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func call(ctx context.Context, hc *http.Client, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return fmt.Errorf("%s %s: %s: %s", method, url, res.Status, bytes.TrimSpace(b))
	}
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}
