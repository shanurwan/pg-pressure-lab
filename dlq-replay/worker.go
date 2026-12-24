package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Design is one version of the payout worker. Each adds one safeguard to the one before,
// except mark-first, which is a separate pattern.
type Design struct {
	Name        string
	MarkFirst   bool // record the event as processed, then pay
	StableKey   bool // the provider key is the advance ID, the same on every attempt
	CheckStatus bool // re-read the advance and stop if it was cancelled
	Lookup      bool // after a failed attempt, ask the provider before paying again
	Sweep       bool // re-send unfinished advances from the database, not only from the DLQ
}

var designs = []Design{
	{Name: "mark-first", MarkFirst: true, StableKey: true},
	{Name: "new-key"},
	{Name: "stable-key", StableKey: true},
	{Name: "status-check", StableKey: true, CheckStatus: true},
	{Name: "lookup", StableKey: true, CheckStatus: true, Lookup: true},
	{Name: "lookup-sweep", StableKey: true, CheckStatus: true, Lookup: true, Sweep: true},
}

const maxAttempts = 3

type event struct {
	ID   string `json:"id"`
	Type string `json:"type"` // request or cancel
}

type cell struct {
	Brokers, DSN, Schema, URL string
	Design                    Design
}

func (c cell) topic(s string) string { return c.Schema + "." + s }

type worker struct {
	cell
	db *pgxpool.Pool
	hc *http.Client
}

var (
	errUnclear  = errors.New("no reply: the payout may or may not have happened")
	errProvider = errors.New("the provider replied with an error")
)

func (w *worker) pay(ctx context.Context, id, key string) error {
	if !w.Design.StableKey {
		key = rand.Text()
	}
	b, _ := json.Marshal(payReq{Key: key, Ref: id})
	req, _ := http.NewRequestWithContext(ctx, "POST", w.URL+"/payouts", bytes.NewReader(b))
	res, err := w.hc.Do(req)
	if err != nil {
		return errUnclear
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return errProvider
	}
	return nil
}

func (w *worker) alreadyPaid(ctx context.Context, id string) (bool, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", w.URL+"/payouts/"+id, nil)
	res, err := w.hc.Do(req)
	if err != nil {
		return false, err
	}
	res.Body.Close()
	switch res.StatusCode {
	case 200:
		return true, nil
	case 404:
		return false, nil
	}
	return false, fmt.Errorf("lookup: %d", res.StatusCode)
}

// handle processes one event. An error means: try again later.
func (w *worker) handle(ctx context.Context, e event) error {
	conn, err := w.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// One event per advance at a time, across the main and the retry consumer.
	if _, err := conn.Exec(ctx, `select pg_advisory_lock(hashtext($1))`, w.Schema+e.ID); err != nil {
		return err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `select pg_advisory_unlock(hashtext($1))`, w.Schema+e.ID)

	set := func(status string) error {
		_, err := conn.Exec(ctx, `update advances set status=$2 where id=$1`, e.ID, status)
		return err
	}
	var status string
	var keyNo int
	var refused bool // the provider answered the last attempt with an error
	if err := conn.QueryRow(ctx, `select status, key_no, refused from advances where id=$1`, e.ID).Scan(&status, &keyNo, &refused); err != nil {
		return err
	}
	if status == "paid" {
		return nil
	}
	if w.Design.Lookup && status == "sending" {
		paid, err := w.alreadyPaid(ctx, e.ID)
		if err != nil {
			return err
		}
		if paid {
			return set("paid")
		}
		// The provider may have saved its error under the old key, so move to a new one.
		// After a lost reply keep the old key: that request may still be on its way.
		if refused {
			keyNo++
		}
	}
	if e.Type == "cancel" {
		_, err := conn.Exec(ctx, `update advances set status='cancelled', cancelled=true where id=$1`, e.ID)
		return err
	}
	if w.Design.CheckStatus && status == "cancelled" {
		return nil
	}
	if w.Design.MarkFirst {
		tag, err := conn.Exec(ctx, `insert into processed values ($1) on conflict do nothing`, e.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
	}
	if w.Design.Lookup {
		if _, err := conn.Exec(ctx, `update advances set status='sending', key_no=$2, refused=false where id=$1`, e.ID, keyNo); err != nil {
			return err
		}
	}
	if err := w.pay(ctx, e.ID, fmt.Sprintf("%s-%d", e.ID, keyNo)); err != nil {
		if w.Design.Lookup && errors.Is(err, errProvider) {
			_, _ = conn.Exec(ctx, `update advances set refused=true where id=$1`, e.ID)
		}
		return err
	}
	return set("paid")
}

// process handles a record and parks it on the retry topic or the DLQ if it fails.
func (w *worker) process(ctx context.Context, cl *kgo.Client, r *kgo.Record) error {
	var e event
	if err := json.Unmarshal(r.Value, &e); err != nil {
		return err
	}
	attempt := 1
	for _, h := range r.Headers {
		switch h.Key {
		case "attempt":
			attempt, _ = strconv.Atoi(string(h.Value))
		case "not-before":
			ms, _ := strconv.ParseInt(string(h.Value), 10, 64)
			time.Sleep(time.Until(time.UnixMilli(ms)))
		}
	}
	if w.handle(ctx, e) == nil {
		return nil
	}
	next := &kgo.Record{Topic: w.topic("dlq"), Key: r.Key, Value: r.Value}
	if attempt < maxAttempts {
		wait := time.Duration(attempt) * 200 * time.Millisecond
		next.Topic = w.topic("retry")
		next.Headers = []kgo.RecordHeader{
			{Key: "attempt", Value: []byte(strconv.Itoa(attempt + 1))},
			{Key: "not-before", Value: []byte(strconv.FormatInt(time.Now().Add(wait).UnixMilli(), 10))},
		}
	}
	return cl.ProduceSync(ctx, next).FirstErr()
}

// consume reads one topic and commits a batch only after every record in it is handled.
func (w *worker) consume(ctx context.Context, name string) error {
	cl, err := kgo.NewClient(kgo.SeedBrokers(w.Brokers), kgo.ConsumerGroup(w.topic(name)),
		kgo.ConsumeTopics(w.topic(name)), kgo.InstanceID("w0"), kgo.DisableAutoCommit(),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.FetchMaxWait(100*time.Millisecond))
	if err != nil {
		return err
	}
	defer cl.Close()
	for ctx.Err() == nil {
		fs := cl.PollRecords(ctx, 60)
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		fs.EachPartition(func(p kgo.FetchTopicPartition) {
			wg.Go(func() {
				for _, r := range p.Records {
					if err := w.process(ctx, cl, r); err != nil {
						errs <- err
						return
					}
				}
			})
		})
		wg.Wait()
		select {
		case err := <-errs:
			return err // exit without committing; the batch is read again
		default:
		}
		if err := cl.CommitRecords(ctx, fs.Records()...); err != nil {
			return err
		}
	}
	return nil
}

func runWorker(ctx context.Context, c cell) error {
	cfg, err := pgxpool.ParseConfig(c.DSN)
	if err != nil {
		return err
	}
	cfg.MaxConns = 4
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.ConnConfig.RuntimeParams["search_path"] = c.Schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return err
	}
	w := &worker{cell: c, db: db, hc: &http.Client{Timeout: 2 * time.Second}}
	errs := make(chan error, 2)
	go func() { errs <- w.consume(ctx, "main") }()
	go func() { errs <- w.consume(ctx, "retry") }()
	return <-errs
}
