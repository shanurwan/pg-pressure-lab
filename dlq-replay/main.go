// dlq-replay sends salary advances through a Kafka payout worker, breaks the payout
// provider, replays the dead-letter queue, and compares the provider's payouts with the app's records.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
)

type Scenario struct {
	Name       string
	Fault      Fault
	Cancel     bool   // affected workers cancel while their advance is in the DLQ
	ExpireKeys bool   // the provider forgets its idempotency keys before the replay
	ExpireDLQ  bool   // Kafka retention deletes the DLQ before the replay
	Breaks     string // a design this fault must break, or the fault did not happen
}

var scenarios = []Scenario{
	{Name: "no fault"},
	{Name: "reply lost once", Fault: LoseOnce, Breaks: "new-key"},
	{Name: "worker killed", Fault: KillWorker, Breaks: "new-key"},
	{Name: "outage, DLQ replayed", Fault: Down, Breaks: "mark-first"},
	{Name: "error saved under the key, DLQ replayed", Fault: SaveError, Breaks: "stable-key"},
	{Name: "replies lost, DLQ replayed after keys expire", Fault: LoseReply, ExpireKeys: true, Breaks: "stable-key"},
	{Name: "outage, cancelled before replay", Fault: Down, Cancel: true, Breaks: "stable-key"},
	{Name: "outage, DLQ expired before replay", Fault: Down, ExpireDLQ: true, Breaks: "lookup"},
}

type Result struct {
	Scenario string `json:"scenario"`
	Design   string `json:"design"`
	Seed     int64  `json:"seed"`
	InDLQ    int64  `json:"in_dlq"`
	Verdict
}

func advanceID(i int) string { return fmt.Sprintf("adv-%05d", i) }

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func startWorker(c cell) *exec.Cmd {
	b, _ := json.Marshal(c)
	cmd := exec.Command("/proc/self/exe")
	cmd.Env = append(os.Environ(), "DRILL_WORKER="+string(b))
	cmd.Stderr = os.Stderr
	check(cmd.Start())
	return cmd
}

func stop(cmd *exec.Cmd) { _ = cmd.Process.Kill(); _ = cmd.Wait() }

func send(ctx context.Context, cl *kgo.Client, topic, id, typ string) {
	b, _ := json.Marshal(event{ID: id, Type: typ})
	check(cl.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte(id), Value: b}).FirstErr())
}

// waitIdle returns once the main and retry groups have committed everything, three checks in a row.
func waitIdle(ctx context.Context, adm *kadm.Client, c cell) {
	for idle := 0; idle < 3; {
		time.Sleep(150 * time.Millisecond)
		lag := int64(0)
		for _, n := range []string{"main", "retry"} {
			committed, err := adm.FetchOffsets(ctx, c.topic(n))
			check(err)
			ends, err := adm.ListEndOffsets(ctx, c.topic(n))
			check(err)
			ends.Each(func(o kadm.ListedOffset) {
				at := int64(0)
				if r, ok := committed.Lookup(o.Topic, o.Partition); ok && r.At > 0 {
					at = r.At
				}
				lag += o.Offset - at
			})
		}
		if lag == 0 {
			idle++
		} else {
			idle = 0
		}
	}
}

func dlqSize(ctx context.Context, adm *kadm.Client, topic string) int64 {
	s, err := adm.ListStartOffsets(ctx, topic)
	check(err)
	e, err := adm.ListEndOffsets(ctx, topic)
	check(err)
	eo, _ := e.Lookup(topic, 0)
	so, _ := s.Lookup(topic, 0)
	return eo.Offset - so.Offset
}

// replay copies everything in the DLQ back to the main topic, as a redrive tool does.
func replay(ctx context.Context, brokers string, cl *kgo.Client, c cell, n int64) {
	if n == 0 {
		return
	}
	in, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.ConsumeTopics(c.topic("dlq")),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.FetchMaxWait(100*time.Millisecond))
	check(err)
	defer in.Close()
	for n > 0 {
		for _, r := range in.PollFetches(ctx).Records() {
			check(cl.ProduceSync(ctx, &kgo.Record{Topic: c.topic("main"), Key: r.Key, Value: r.Value}).FirstErr())
			n--
		}
		check(ctx.Err())
	}
}

func runCell(brokers, dsn string, idx int, s Scenario, d Design, seed int64, count int) (res Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s / %s / seed %d: %v", s.Name, d.Name, seed, r)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p := NewProvider(s.Fault, seed)
	defer p.srv.Close()
	c := cell{Brokers: brokers, DSN: dsn, Schema: fmt.Sprintf("c%d_%d", time.Now().Unix(), idx), URL: p.srv.URL, Design: d}

	cfg, err := pgxpool.ParseConfig(dsn)
	check(err)
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["search_path"] = c.Schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	check(err)
	defer db.Close()
	_, err = db.Exec(ctx, `create schema `+c.Schema)
	check(err)
	_, err = db.Exec(ctx, `create table advances (id text primary key, status text not null default 'requested', cancelled bool not null default false, key_no int not null default 0, refused bool not null default false)`)
	check(err)
	_, err = db.Exec(ctx, `create table processed (id text primary key)`)
	check(err)
	_, err = db.Exec(ctx, `insert into advances(id) select 'adv-'||lpad(i::text,5,'0') from generate_series(0,$1::int-1) i`, count)
	check(err)

	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
	check(err)
	defer cl.Close()
	adm := kadm.NewClient(cl)
	_, err = adm.CreateTopic(ctx, 3, 1, nil, c.topic("main"))
	check(err)
	for _, n := range []string{"retry", "dlq"} {
		_, err = adm.CreateTopic(ctx, 1, 1, nil, c.topic(n))
		check(err)
	}
	defer adm.DeleteTopics(context.Background(), c.topic("main"), c.topic("retry"), c.topic("dlq"))

	var mu sync.Mutex
	w := startWorker(c)
	defer func() { mu.Lock(); defer mu.Unlock(); stop(w) }()
	p.kill = func() {
		mu.Lock()
		defer mu.Unlock()
		stop(w)
		w = startWorker(c)
	}
	for i := range count {
		send(ctx, cl, c.topic("main"), advanceID(i), "request")
	}
	waitIdle(ctx, adm, c)

	res = Result{Scenario: s.Name, Design: d.Name, Seed: seed, InDLQ: dlqSize(ctx, adm, c.topic("dlq"))}
	p.Recover()
	if s.ExpireKeys {
		p.ExpireKeys()
	}
	if s.Cancel {
		for i := range count {
			if affected(advanceID(i), seed) {
				send(ctx, cl, c.topic("main"), advanceID(i), "cancel")
			}
		}
		waitIdle(ctx, adm, c)
	}
	if s.ExpireDLQ {
		var os kadm.Offsets
		os.AddOffset(c.topic("dlq"), 0, res.InDLQ, -1)
		_, err = adm.DeleteRecords(ctx, os)
		check(err)
	}
	replay(ctx, brokers, cl, c, dlqSize(ctx, adm, c.topic("dlq")))
	waitIdle(ctx, adm, c)

	load := func() (as []Advance) {
		rows, err := db.Query(ctx, `select id, status, cancelled from advances order by id`)
		check(err)
		defer rows.Close()
		for rows.Next() {
			var a Advance
			check(rows.Scan(&a.ID, &a.Status, &a.Cancelled))
			as = append(as, a)
		}
		check(rows.Err())
		return as
	}
	if d.Sweep {
		for _, a := range load() {
			if a.Status != "paid" && a.Status != "cancelled" {
				send(ctx, cl, c.topic("main"), a.ID, "request")
			}
		}
		waitIdle(ctx, adm, c)
	}
	res.Verdict = judge(load(), p.Paid)
	res.Affected = p.Hits()
	_, err = db.Exec(ctx, `drop schema `+c.Schema+` cascade`)
	check(err)
	return res, nil
}

// verify fails a run whose zeros prove nothing because the fault never happened.
func verify(s Scenario, r Result) error {
	switch {
	case (r.Design == "lookup-sweep" || s.Fault == None) && r.Wrong() != 0:
		return fmt.Errorf("expected 0 wrong")
	case s.Fault != None && r.Affected == 0:
		return fmt.Errorf("the fault did not happen")
	case s.Fault == KillWorker && r.Affected != maxKills:
		return fmt.Errorf("expected %d kills", maxKills)
	case s.Breaks == r.Design && r.Wrong() < r.Affected:
		return fmt.Errorf("expected this design to fail for every affected advance")
	}
	parks := s.Fault == Down || s.Fault == LoseReply || s.Fault == SaveError
	if parks && r.Design != "mark-first" && r.InDLQ != int64(r.Affected) {
		return fmt.Errorf("expected every affected advance in the DLQ")
	}
	return nil
}

func table(rs []Result) string {
	var b strings.Builder
	b.WriteString("| Scenario |")
	for _, d := range designs {
		b.WriteString(" `" + d.Name + "` |")
	}
	b.WriteString("\n|---|" + strings.Repeat("---:|", len(designs)) + "\n")
	for _, s := range scenarios {
		b.WriteString("| " + s.Name + " |")
		for _, d := range designs {
			lo, hi := 1<<30, 0
			sum := Verdict{}
			for _, r := range rs {
				if r.Scenario == s.Name && r.Design == d.Name {
					lo, hi = min(lo, r.Wrong()), max(hi, r.Wrong())
					sum.Twice += r.Twice
					sum.Never += r.Never
					sum.AfterCancel += r.AfterCancel
					sum.Unrecorded += r.Unrecorded
				}
			}
			var why []string
			for _, k := range []struct {
				n int
				s string
			}{{sum.Twice, "paid twice"}, {sum.Never, "never paid"}, {sum.AfterCancel, "paid after cancel"}, {sum.Unrecorded, "paid, not recorded"}} {
				if k.n > 0 {
					why = append(why, k.s)
				}
			}
			n := fmt.Sprint(lo)
			if hi != lo {
				n = fmt.Sprintf("%d–%d", lo, hi)
			}
			b.WriteString(" " + strings.TrimSpace(n+" "+strings.Join(why, ", ")) + " |")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func main() {
	if v := os.Getenv("DRILL_WORKER"); v != "" {
		var c cell
		check(json.Unmarshal([]byte(v), &c))
		log.Fatal(runWorker(context.Background(), c))
	}
	brokers := flag.String("brokers", "localhost:9092", "Kafka bootstrap address")
	dsn := flag.String("dsn", "postgres://postgres:drill@localhost:5432/postgres", "Postgres connection string")
	seeds := flag.Int("seeds", 3, "number of seeds")
	count := flag.Int("advances", 300, "advances per run")
	parallel := flag.Int("parallel", 8, "runs at the same time")
	out := flag.String("out", "results", "output folder")
	flag.Parse()

	type job struct {
		s    Scenario
		d    Design
		seed int64
	}
	var jobs []job
	for seed := range *seeds {
		for _, s := range scenarios {
			for _, d := range designs {
				jobs = append(jobs, job{s, d, int64(seed + 1)})
			}
		}
	}
	results := make([]Result, len(jobs))
	errs := make([]error, len(jobs))
	sem := make(chan struct{}, *parallel)
	var wg sync.WaitGroup
	start := time.Now()
	for i, j := range jobs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i], errs[i] = runCell(*brokers, *dsn, i, j.s, j.d, j.seed, *count)
		})
	}
	wg.Wait()
	failed := false
	for _, e := range errs {
		if e != nil {
			log.Print(e)
			failed = true
		}
	}
	if failed {
		log.Fatal("some runs did not finish; no results written")
	}
	raw, _ := json.MarshalIndent(results, "", " ")
	check(os.WriteFile(*out+"/raw.json", append(raw, '\n'), 0o644))
	t := table(results)
	check(os.WriteFile(*out+"/summary.md", []byte(t), 0o644))
	fmt.Print(t)
	log.Printf("%d runs in %s", len(jobs), time.Since(start).Round(time.Second))
	for i, r := range results {
		if err := verify(jobs[i].s, r); err != nil {
			log.Fatalf("%v: %+v", err, r)
		}
	}
}
