package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

type Scenario struct {
	Name string
	What string
	Fault
	loseFirstAdviceReply bool
	sharedTIDs           bool
}

var scenarios = []Scenario{
	{Name: "balance-listing", What: "the balance listed for stand-in equals the balance the issuer would use"},
	{Name: "shared-tid", What: "healthy, but 5% of purchases reuse a TID from another card", Fault: NoFault, sharedTIDs: true},
	{Name: "down", What: "nothing reaches the issuer, then it returns", Fault: Refuse},
	{Name: "advice-repeated", What: "as down, and the first answer to every advice is lost", Fault: Refuse, loseFirstAdviceReply: true},
	{Name: "replies-lost", What: "the issuer handles authorisations but its answers are too late", Fault: LoseReplies},
	{Name: "originals-late", What: "queued authorisations are handled after their own advices", Fault: DeliverLate},
}

type Config struct {
	URL       string
	Rate      float64
	Duration  time.Duration
	Open      time.Duration
	Shut      time.Duration
	Timeout   time.Duration
	Resends   int
	Limit     fast.Cents
	Interval  time.Duration
	Exhaust   int
	Accounts  int
	Seed      uint64
	DrainWait time.Duration
}

// The first cards are set aside. Each has 60.00 and makes two purchases inside the
// window: 55.00, above the stand-in limit, then 10.00. An issuer that handles both
// but is not heard says yes then no, while stand-in says no then yes.
const probes = 5

func probePurchases(c Config) []Purchase {
	var out []Purchase
	for i := range probes {
		tok := fmt.Sprintf("card-%05d", i)
		out = append(out,
			Purchase{At: c.Open + 100*time.Millisecond, Token: tok, TID: fmt.Sprintf("%019d", 10+i), Amount: 5500},
			Purchase{At: c.Open + 600*time.Millisecond, Token: tok, TID: fmt.Sprintf("%019d", 20+i), Amount: 1000})
	}
	return out
}

func (c Config) check() error {
	switch {
	case c.Rate <= 0 || c.Interval <= 0 || c.Timeout <= 0 || c.Resends < 0 || c.Exhaust < 1:
		return errors.New("-rate, -advice-interval, -timeout and -exhaust must be positive, -resends not negative")
	case c.Open < 0 || c.Open >= c.Shut || c.Shut > c.Duration:
		return errors.New("need 0 <= -from < -to <= -duration")
	case c.Accounts <= probes:
		return fmt.Errorf("-accounts must be above %d", probes)
	}
	return nil
}

func newAccounts(n int, r *rand.Rand) []fast.Account {
	out := make([]fast.Account, n)
	for i := range out {
		out[i] = fast.Account{Token: fmt.Sprintf("card-%05d", i), Actual: fast.Cents(5000 + r.IntN(45000)), Blocked: fast.Cents(r.IntN(3000))}
	}
	for i := range probes {
		out[i].Actual, out[i].Blocked = 6000, 0
	}
	return out
}

func plan(c Config, sharedTIDs bool, r *rand.Rand) []Purchase {
	var out []Purchase
	used := map[key]bool{}
	for at, n := 0.0, 0; ; n++ {
		at += r.ExpFloat64() / c.Rate
		if at >= c.Duration.Seconds() {
			return out
		}
		p := Purchase{At: time.Duration(at * float64(time.Second)), Token: fmt.Sprintf("card-%05d", probes+r.IntN(c.Accounts-probes)),
			TID: fmt.Sprintf("%019d", 1_000_000+n), Amount: fast.Cents(100 + r.IntN(9900))}
		if sharedTIDs && n > 0 && r.Float64() < 0.05 {
			other := out[r.IntN(len(out))]
			if !used[key{p.Token, other.TID}] {
				p.TID = other.TID
			}
		}
		used[key{p.Token, p.TID}] = true
		out = append(out, p)
	}
}

func Run(ctx context.Context, c Config, s Scenario) (Result, error) {
	res := Result{Scenario: s.Name}
	rng := rand.New(rand.NewPCG(c.Seed, 7))
	accounts := newAccounts(c.Accounts, rng)
	hc := &http.Client{Timeout: 30 * time.Second}
	if err := call(ctx, hc, http.MethodPost, c.URL+"/drill/reset", accounts, nil); err != nil {
		return res, err
	}
	link := NewLink(c.URL, c.Timeout)
	link.loseFirstAdviceReply = s.loseFirstAdviceReply
	if s.Name == "balance-listing" {
		return checkListing(ctx, c, link, hc, accounts, res)
	}

	p := &Processor{link: link, resends: c.Resends, limit: c.Limit, advices: c.Interval, exhaust: c.Exhaust, listed: map[string]fast.Cents{}, start: time.Now()}
	for _, a := range accounts {
		p.listed[a.Token] = a.Actual - a.Blocked
	}
	fctx, stop := context.WithCancel(ctx)
	defer stop()
	forwarding := make(chan struct{})
	go func() { p.Forward(fctx); close(forwarding) }()

	open, shut := c.Open, c.Shut
	if s.Fault == NoFault {
		open, shut = 0, 0
	} else {
		time.AfterFunc(time.Until(p.start.Add(open)), func() { link.Break(s.Fault) })
		time.AfterFunc(time.Until(p.start.Add(shut)), link.Restore)
	}
	buys := plan(c, s.sharedTIDs, rng)
	if s.Fault != NoFault {
		buys = append(buys, probePurchases(c)...)
		slices.SortStableFunc(buys, func(a, b Purchase) int { return cmp.Compare(a.At, b.At) })
	}
	var wg sync.WaitGroup
	for _, b := range buys {
		if !sleep(ctx, time.Until(p.start.Add(b.At))) {
			return res, ctx.Err()
		}
		wg.Add(1)
		go func() { defer wg.Done(); p.Purchase(ctx, b) }()
	}
	wg.Wait()
	for deadline := time.Now().Add(c.DrainWait); p.waiting() > 0 && time.Now().Before(deadline); {
		if !sleep(ctx, 50*time.Millisecond) {
			return res, ctx.Err()
		}
	}
	stop()
	<-forwarding
	stuck := p.abandon()
	link.late.Wait()

	var st fast.State
	if err := call(ctx, hc, http.MethodGet, c.URL+"/drill/state", nil, &st); err != nil {
		return res, err
	}
	res.Purchases, res.Errors = len(p.done), Compare(p.done, st.Postings)
	res.Errors.Accounts = CheckAccounts(accounts, st)
	liveApprovals, cards := 0, map[string]int{}
	for _, o := range p.done {
		cards[o.TID]++
		if !o.standIn {
			if o.approved {
				liveApprovals++
			}
			continue
		}
		res.StandIn++
		if o.approved {
			res.StandInOK++
		}
		if de39, ok := link.unheard.Load(o.rid); ok && (de39 == fast.Approved) != o.approved {
			if o.approved {
				res.IssuerNoStandInYes++
			} else {
				res.IssuerYesStandInNo++
			}
		}
	}
	shared := 0
	for _, n := range cards {
		if n > 1 {
			shared++
		}
	}
	res.AdvicePeak, res.AdviceAttempts, res.AdviceLost, res.LateFailed = p.peak, p.attempts, p.lost, int(link.lateError.Load())
	if res.StandIn > 0 && shut > 0 {
		res.DrainSeconds = max(0, (p.drained - shut).Seconds())
	}
	res.timings(p.done, open, shut)
	res.judge(s, stuck, liveApprovals, shared)
	return res, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// judge fails a run on wrong money, and also on a run that proved nothing.
func (r *Result) judge(s Scenario, stuck, liveApprovals, sharedTIDs int) {
	var money, invalid []string
	if n := r.Errors.Total() - r.Errors.Accounts; n > 0 {
		money = append(money, fmt.Sprintf("%d purchases with wrong money", n))
	}
	if n := r.Errors.Accounts; n > 0 {
		money = append(money, fmt.Sprintf("%d cards whose balance does not match their postings", n))
	}
	if stuck > 0 {
		invalid = append(invalid, fmt.Sprintf("%d advices still queued when -drain-wait ran out", stuck))
	}
	if r.AdviceLost > 0 {
		invalid = append(invalid, fmt.Sprintf("%d advices given up after -exhaust attempts", r.AdviceLost))
	}
	if r.LateFailed > 0 {
		invalid = append(invalid, fmt.Sprintf("%d late deliveries failed", r.LateFailed))
	}
	if liveApprovals == 0 {
		invalid = append(invalid, "not a test: the issuer approved nothing live")
	}
	if s.sharedTIDs && sharedTIDs == 0 {
		invalid = append(invalid, "not a test: no TID was shared between cards")
	}
	if s.Fault != NoFault && (r.StandInOK == 0 || r.StandInOK == r.StandIn) {
		invalid = append(invalid, "not a test: stand-in did not both approve and decline")
	}
	if s.Fault == LoseReplies && (r.IssuerNoStandInYes == 0 || r.IssuerYesStandInNo == 0) {
		invalid = append(invalid, "not a test: issuer and stand-in did not disagree both ways")
	}
	r.NotATest = len(invalid) > 0
	r.Reason = strings.Join(append(money, invalid...), "; ")
	r.Pass = r.Reason == ""
}

// checkListing makes one small purchase on 50 cards that already hold funds, and
// compares the balance each answer lists with the issuer's own books.
func checkListing(ctx context.Context, c Config, link *Link, hc *http.Client, accounts []fast.Account, res Result) (Result, error) {
	listed := map[string]fast.Cents{}
	missing := 0
	for i, a := range accounts[:min(50, len(accounts))] {
		m := fast.Request{MessageType: fast.Auth, Token: a.Token, TID: fmt.Sprintf("%019d", i+1), RID: fmt.Sprint(i + 1), Amount: 100}
		r, err := link.post(ctx, m, 5*time.Second)
		if err != nil {
			return res, err
		}
		res.Purchases++
		if r.Shadow == nil || len(r.Shadow.Balances) == 0 {
			missing++
			continue
		}
		listed[a.Token] = r.Shadow.Balances[0].Available()
	}
	var st fast.State
	if err := call(ctx, hc, http.MethodGet, c.URL+"/drill/state", nil, &st); err != nil {
		return res, err
	}
	now := map[string]fast.Account{}
	for _, a := range st.Accounts {
		now[a.Token] = a
	}
	var over fast.Cents
	for token, l := range listed {
		a, ok := now[token]
		if diff := l - (a.Actual - a.Blocked); !ok || diff != 0 {
			res.ListedWrong++
			over += diff
		}
	}
	res.ListedWrong += missing
	res.Errors.Accounts = CheckAccounts(accounts, st)
	var why []string
	if res.ListedWrong > 0 {
		why = append(why, fmt.Sprintf("%d of %d cards list the wrong balance or none (sum of differences %s)", res.ListedWrong, res.Purchases, over))
	}
	if n := res.Errors.Accounts; n > 0 {
		why = append(why, fmt.Sprintf("%d cards whose balance does not match their postings", n))
	}
	if len(st.Postings) == 0 {
		why, res.NotATest = append(why, "not a test: the issuer approved nothing"), true
	}
	res.Reason = strings.Join(why, "; ")
	res.Pass = res.Reason == ""
	return res, nil
}
