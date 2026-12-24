package main

import (
	"slices"
	"time"

	"github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"
)

// Errors counts purchases where the issuer's books disagree with what the card
// network was told, and the money involved.
type Errors struct {
	ChargedTwice       int        `json:"charged_twice"`
	ChargedButDeclined int        `json:"charged_but_declined"`
	ApprovedNotCharged int        `json:"approved_not_charged"`
	Other              int        `json:"other"`
	Accounts           int        `json:"accounts_off"` // balance does not match the postings
	Amount             fast.Cents `json:"wrong_amount"`
}

// CheckAccounts counts cards whose balance is not the starting one plus their postings.
func CheckAccounts(start []fast.Account, st fast.State) (off int) {
	moved, now := map[string]fast.Cents{}, map[string]fast.Account{}
	for _, p := range st.Postings {
		moved[p.Token] += p.Amount
	}
	for _, a := range st.Accounts {
		now[a.Token] = a
	}
	for _, a := range start {
		if b, ok := now[a.Token]; !ok || b.Actual != a.Actual || b.Blocked != a.Blocked+moved[a.Token] {
			off++
		}
	}
	return off
}

func (e Errors) Total() int {
	return e.ChargedTwice + e.ChargedButDeclined + e.ApprovedNotCharged + e.Other + e.Accounts
}

type key struct{ token, tid string }

// Compare checks every purchase against the postings made for it.
func Compare(done []outcome, postings []fast.Posting) Errors {
	held := map[key]fast.Cents{}
	for _, p := range postings {
		held[key{p.Token, p.TID}] += p.Amount
	}
	var e Errors
	for _, o := range done {
		k := key{o.Token, o.TID}
		got := held[k]
		delete(held, k)
		var want fast.Cents
		if o.approved {
			want = o.Amount
		}
		if got == want {
			continue
		}
		e.Amount += max(got-want, want-got)
		switch {
		case o.approved && got > want:
			e.ChargedTwice++
		case !o.approved && got > 0:
			e.ChargedButDeclined++
		case o.approved && got == 0:
			e.ApprovedNotCharged++
		default:
			e.Other++
		}
	}
	for _, left := range held { // money moved for a purchase nobody made
		if left != 0 {
			e.Other++
			e.Amount += max(left, -left)
		}
	}
	return e
}

// Result is one scenario's report.
type Result struct {
	Scenario  string `json:"scenario"`
	Pass      bool   `json:"pass"`
	Reason    string `json:"reason,omitempty"`
	Purchases int    `json:"purchases"`
	StandIn   int    `json:"decided_by_stand_in"`
	StandInOK int    `json:"approved_by_stand_in"`
	Errors    Errors `json:"errors"`

	// Purchases where stand-in and an answer that came too late disagreed.
	IssuerYesStandInNo int `json:"issuer_approved_stand_in_declined"`
	IssuerNoStandInYes int `json:"issuer_declined_stand_in_approved"`

	ListedWrong int  `json:"cards_listing_wrong_balance"`
	NotATest    bool `json:"not_a_test"` // the run failed for a reason other than money

	AdvicePeak     int     `json:"advice_queue_peak"`
	AdviceAttempts int     `json:"advice_attempts"`
	AdviceLost     int     `json:"advices_given_up"`
	LateFailed     int     `json:"late_deliveries_failed"`
	DrainSeconds   float64 `json:"advice_drain_seconds_after_window"`
	// RecoverySecs is how long after the window the last purchase was still decided by stand-in.
	RecoverySecs float64 `json:"recovery_seconds"`
	P99Millis    float64 `json:"live_answer_p99_ms_outside_window"`

	// Timeline has one entry per second of sending: [answered live, decided by stand-in].
	Timeline [][2]int `json:"timeline,omitempty"`
}

func (r *Result) timings(done []outcome, open, shut time.Duration) {
	var lat []time.Duration
	last := shut
	for _, o := range done {
		sec := int(o.sentAt.Seconds())
		for len(r.Timeline) <= sec {
			r.Timeline = append(r.Timeline, [2]int{})
		}
		if o.standIn {
			r.Timeline[sec][1]++
			last = max(last, o.sentAt)
			continue
		}
		r.Timeline[sec][0]++
		if o.sentAt < open || o.sentAt >= shut {
			lat = append(lat, o.latency)
		}
	}
	if len(lat) > 0 {
		slices.Sort(lat)
		r.P99Millis = float64(lat[(len(lat)-1)*99/100].Microseconds()) / 1000
	}
	r.RecoverySecs = (last - shut).Seconds()
}
