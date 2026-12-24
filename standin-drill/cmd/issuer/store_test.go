package main

import (
	"context"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

func open(t *testing.T, mode Mode) *Store {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	s, err := OpenStore(context.Background(), url, "test_"+string(mode), mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// Every order in which one 40.00 purchase can reach an issuer whose answer missed
// the deadline, and the money each mode ends up holding.
func TestOrderings(t *testing.T) {
	const amount = 4000
	auth := fast.Request{MessageType: fast.Auth, Token: "a", TID: "1", RID: "10", Amount: amount}
	advice := func(d string) fast.Request {
		return fast.Request{MessageType: fast.Advice, Token: "a", TID: "1", RID: "11", OriginalRID: "10", Amount: amount, Decision: d}
	}
	second := func(d string) fast.Request { a := advice(d); a.RID = "12"; return a }
	ok, no := advice(fast.Approved), advice(fast.Declined)
	cases := []struct {
		name            string
		funds           fast.Cents
		msgs            []fast.Request
		want            fast.Cents // what the network's answer requires
		none, tid, skip fast.Cents // what the weaker modes hold
	}{
		{"answered, resent", 10000, []fast.Request{auth, auth}, amount, 2 * amount, amount, amount},
		{"never arrived, stand-in approved", 10000, []fast.Request{ok}, amount, amount, amount, amount},
		{"advice delivered twice", 10000, []fast.Request{ok, ok}, amount, 2 * amount, amount, amount},
		{"approved, then stand-in approved", 10000, []fast.Request{auth, ok}, amount, 2 * amount, amount, amount},
		{"stand-in approved, original late", 10000, []fast.Request{ok, auth}, amount, 2 * amount, amount, 2 * amount},
		{"approved, then stand-in declined", 10000, []fast.Request{auth, no}, 0, amount, amount, amount},
		{"stand-in declined, original late", 10000, []fast.Request{no, auth}, 0, amount, 0, amount},
		{"declined, then stand-in approved", 1000, []fast.Request{auth, ok}, amount, amount, 0, 0},
		{"stand-in declined twice, original late", 10000, []fast.Request{no, no, auth, auth}, 0, 2 * amount, 0, amount},
		{"declined by advice twice, new RID", 10000, []fast.Request{auth, no, second(fast.Declined)}, 0, amount, amount, amount},
		{"approved by advice twice, new RID", 1000, []fast.Request{auth, ok, second(fast.Approved)}, amount, 2 * amount, 0, 0},
	}
	for _, mode := range []Mode{None, TIDOnly, SkipIfProcessed, FinalOutcome} {
		s := open(t, mode)
		for _, c := range cases {
			t.Run(string(mode)+"/"+c.name, func(t *testing.T) {
				ctx := context.Background()
				if err := s.Reset(ctx, []fast.Account{{Token: "a", Actual: c.funds}}); err != nil {
					t.Fatal(err)
				}
				for _, m := range c.msgs {
					if _, _, err := s.Handle(ctx, m); err != nil {
						t.Fatal(err)
					}
				}
				st, err := s.State(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var got fast.Cents
				for _, p := range st.Postings {
					got += p.Amount
				}
				want := map[Mode]fast.Cents{None: c.none, TIDOnly: c.tid, SkipIfProcessed: c.skip, FinalOutcome: c.want}[mode]
				if got != want || st.Accounts[0].Blocked != want {
					t.Fatalf("holds %v (account %v), want %v", got, st.Accounts[0].Blocked, want)
				}
			})
		}
	}
}

func TestSameTIDOnTwoCards(t *testing.T) {
	for mode, want := range map[Mode]int{TIDOnly: 1, SkipIfProcessed: 2, FinalOutcome: 2} {
		s, ctx := open(t, mode), context.Background()
		if err := s.Reset(ctx, []fast.Account{{Token: "a", Actual: 10000}, {Token: "b", Actual: 10000}}); err != nil {
			t.Fatal(err)
		}
		for i, tok := range []string{"a", "b"} {
			if _, _, err := s.Handle(ctx, fast.Request{MessageType: fast.Auth, Token: tok, TID: "1", RID: string(rune('5' + i)), Amount: 100}); err != nil {
				t.Fatal(err)
			}
		}
		st, err := s.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Postings) != want {
			t.Errorf("%s: %d postings, want %d", mode, len(st.Postings), want)
		}
	}
}

// An advice and its original reach the issuer at the same moment, on 300 cards.
// The transaction alone does not help: each side can look before the other commits.
func TestAdviceRacesOriginal(t *testing.T) {
	const cards = 300
	for _, noLock := range []bool{false, true} {
		s, ctx := open(t, FinalOutcome), context.Background()
		s.noLock = noLock
		accounts := make([]fast.Account, cards)
		for i := range accounts {
			accounts[i] = fast.Account{Token: strconv.Itoa(i), Actual: 100000}
		}
		if err := s.Reset(ctx, accounts); err != nil {
			t.Fatal(err)
		}
		for _, a := range accounts {
			var wg sync.WaitGroup
			start := make(chan struct{})
			for _, m := range []fast.Request{
				{MessageType: fast.Auth, Token: a.Token, TID: "1", RID: "10", Amount: 4000},
				{MessageType: fast.Advice, Token: a.Token, TID: "1", RID: "11", OriginalRID: "10", Amount: 4000, Decision: fast.Approved},
			} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if _, _, err := s.Handle(ctx, m); err != nil {
						t.Error(err)
					}
				}()
			}
			close(start)
			wg.Wait()
		}
		st, err := s.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		twice := len(st.Postings) - cards
		t.Logf("row lock %t: %d of %d cards charged twice", !noLock, twice, cards)
		if (twice > 0) != noLock {
			t.Errorf("row lock %t: %d cards charged twice", !noLock, twice)
		}
	}
}
