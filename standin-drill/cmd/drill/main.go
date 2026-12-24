// Command drill plays the card processor against an issuer endpoint: it breaks the
// link, stands in, sends the advices, and then compares the issuer's books with
// what the card network was told. It exits 1 if any scenario fails.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

type Report struct {
	Issuer  string   `json:"issuer"`
	Seed    uint64   `json:"seed"`
	Results []Result `json:"results"`
}

func main() {
	c := Config{}
	var cents int
	flag.StringVar(&c.URL, "url", "http://localhost:8080", "issuer base URL")
	flag.Float64Var(&c.Rate, "rate", 40, "purchases per second")
	flag.DurationVar(&c.Duration, "duration", 12*time.Second, "how long to send purchases")
	flag.DurationVar(&c.Open, "from", 3*time.Second, "when the fault starts")
	flag.DurationVar(&c.Shut, "to", 8*time.Second, "when the fault ends")
	flag.DurationVar(&c.Timeout, "timeout", 500*time.Millisecond, "how long to wait for one answer")
	flag.IntVar(&c.Resends, "resends", 3, "resends before standing in")
	flag.IntVar(&cents, "limit", 5000, "largest amount stand-in may approve, in minor units")
	flag.DurationVar(&c.Interval, "advice-interval", time.Second, "pause between rounds of advices")
	flag.IntVar(&c.Exhaust, "exhaust", 100, "attempts before an advice is given up")
	flag.IntVar(&c.Accounts, "accounts", 300, "number of cards")
	flag.Uint64Var(&c.Seed, "seed", 1, "random seed")
	flag.DurationVar(&c.DrainWait, "drain-wait", 20*time.Second, "how long to wait for the advice queue to empty")
	name := flag.String("name", "issuer", "label for the report")
	only := flag.String("scenario", "", "run only this scenario")
	out := flag.String("out", "", "write the JSON report here")
	expect := flag.String("expect-fail", "", "comma-separated scenarios that must fail, all others must pass (to test the drill itself)")
	flag.Parse()
	c.URL = strings.TrimRight(c.URL, "/")
	c.Limit = fast.Cents(cents)
	if err := c.check(); err != nil {
		fmt.Fprintln(os.Stderr, "drill:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	context.AfterFunc(ctx, stop) // a second Ctrl-C ends the process
	if err := waitFor(ctx, c.URL+"/healthz", 30*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "drill:", err)
		os.Exit(2)
	}
	rep := Report{Issuer: *name, Seed: c.Seed}
	ok := true
	mustFail := map[string]bool{}
	for _, n := range strings.Split(*expect, ",") {
		if n == "" {
			continue
		}
		if !slices.ContainsFunc(scenarios, func(s Scenario) bool { return s.Name == n && (*only == "" || *only == n) }) {
			fmt.Fprintf(os.Stderr, "drill: -expect-fail names %q, which will not run\n", n)
			os.Exit(2)
		}
		mustFail[n] = true
	}
	for _, s := range scenarios {
		if *only != "" && *only != s.Name {
			continue
		}
		fmt.Fprintf(os.Stderr, "%s: %s\n", s.Name, s.What)
		r, err := Run(ctx, c, s)
		if err != nil {
			fmt.Fprintln(os.Stderr, "drill:", err)
			os.Exit(2)
		}
		if r.Pass == mustFail[r.Scenario] || r.NotATest {
			ok = false
			if *expect != "" {
				fmt.Fprintf(os.Stderr, "unexpected result: %s pass=%t: %s\n", r.Scenario, r.Pass, r.Reason)
			}
		}
		rep.Results = append(rep.Results, r)
	}
	if len(rep.Results) == 0 {
		fmt.Fprintf(os.Stderr, "drill: no scenario named %q\n", *only)
		os.Exit(2)
	}
	if *out != "" {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err == nil {
			err = os.WriteFile(*out, append(b, '\n'), 0o644)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "drill:", err)
			os.Exit(2)
		}
	}
	print(os.Stdout, rep)
	if !ok {
		os.Exit(1)
	}
}

func waitFor(ctx context.Context, url string, limit time.Duration) error {
	hc := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(limit); ; time.Sleep(300 * time.Millisecond) {
		err := call(ctx, hc, http.MethodGet, url, nil, nil)
		if err == nil || ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
	}
}

func print(w io.Writer, rep Report) {
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(t, "%s\tresult\tpurchases\tstand-in\ttwice\tcharged, declined\tapproved, not charged\twrong amount\trecovery\treason\n", rep.Issuer)
	for _, r := range rep.Results {
		verdict := "PASS"
		if !r.Pass {
			verdict = "FAIL"
		}
		fmt.Fprintf(t, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\t%.1fs\t%s\n", r.Scenario, verdict, r.Purchases, r.StandIn, r.Errors.ChargedTwice, r.Errors.ChargedButDeclined, r.Errors.ApprovedNotCharged, r.Errors.Amount, r.RecoverySecs, r.Reason)
	}
	t.Flush()
}
