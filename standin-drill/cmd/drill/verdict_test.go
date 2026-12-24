package main

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

func TestCompare(t *testing.T) {
	buy := func(tid string, approved bool) outcome {
		return outcome{Purchase: Purchase{Token: "a", TID: tid, Amount: 1000}, approved: approved}
	}
	post := func(tid string, amounts ...fast.Cents) (out []fast.Posting) {
		for _, a := range amounts {
			out = append(out, fast.Posting{Token: "a", TID: tid, Amount: a})
		}
		return out
	}
	cases := []struct {
		name string
		done []outcome
		post []fast.Posting
		want Errors
	}{
		{"right", []outcome{buy("1", true), buy("2", false)}, post("1", 1000), Errors{}},
		{"charged then returned", []outcome{buy("1", false)}, post("1", 1000, -1000), Errors{}},
		{"twice", []outcome{buy("1", true)}, post("1", 1000, 1000), Errors{ChargedTwice: 1, Amount: 1000}},
		{"declined but charged", []outcome{buy("1", false)}, post("1", 1000), Errors{ChargedButDeclined: 1, Amount: 1000}},
		{"approved not charged", []outcome{buy("1", true)}, nil, Errors{ApprovedNotCharged: 1, Amount: 1000}},
		{"partly charged", []outcome{buy("1", true)}, post("1", 400), Errors{Other: 1, Amount: 600}},
		{"unknown purchase", nil, post("9", 1000), Errors{Other: 1, Amount: 1000}},
	}
	for _, c := range cases {
		if got := Compare(c.done, c.post); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A run where the interesting case never came up must not count as a pass.
func TestJudgeRejectsAnEmptyRun(t *testing.T) {
	good := Result{StandIn: 5, StandInOK: 2, IssuerNoStandInYes: 1, IssuerYesStandInNo: 1}
	lost, shared := Scenario{Fault: LoseReplies}, Scenario{Fault: NoFault, sharedTIDs: true}
	cases := []struct {
		name         string
		r            Result
		s            Scenario
		live, shared int
		pass         bool
	}{
		{"good", good, lost, 1, 0, true},
		{"no live approvals", good, lost, 0, 0, false},
		{"stand-in never declined", Result{StandIn: 5, StandInOK: 5, IssuerNoStandInYes: 1, IssuerYesStandInNo: 1}, lost, 1, 0, false},
		{"never disagreed", Result{StandIn: 5, StandInOK: 2}, lost, 1, 0, false},
		{"no shared TID", Result{}, shared, 1, 0, false},
		{"shared TID", Result{}, shared, 1, 1, true},
	}
	for _, c := range cases {
		if c.r.judge(c.s, 0, c.live, c.shared); c.r.Pass != c.pass || c.r.NotATest == c.pass {
			t.Errorf("%s: pass=%t: %s", c.name, c.r.Pass, c.r.Reason)
		}
	}
}

func TestCheckAccounts(t *testing.T) {
	start := []fast.Account{{Token: "a", Actual: 100, Blocked: 10}}
	post := []fast.Posting{{Token: "a", TID: "1", Amount: 5}}
	for want, now := range map[int][]fast.Account{0: {{Token: "a", Actual: 100, Blocked: 15}}, 1: {{Token: "a", Actual: 100, Blocked: 20}}} {
		if got := CheckAccounts(start, fast.State{Accounts: now, Postings: post}); got != want {
			t.Errorf("%v: got %d, want %d", now, got, want)
		}
	}
	if CheckAccounts(start, fast.State{}) != 1 {
		t.Error("a missing card was accepted")
	}
}

func TestPlanNeverRepeatsATIDOnOneCard(t *testing.T) {
	c := Config{Rate: 500, Duration: 10 * time.Second, Accounts: 20}
	seen, shared := map[key]bool{}, map[string]int{}
	for _, p := range plan(c, true, rand.New(rand.NewPCG(1, 1))) {
		k := key{p.Token, p.TID}
		if seen[k] {
			t.Fatalf("%v repeated", k)
		}
		seen[k] = true
		shared[p.TID]++
	}
	n := 0
	for _, c := range shared {
		if c > 1 {
			n++
		}
	}
	if n == 0 {
		t.Fatal("no TID shared between cards")
	}
}
