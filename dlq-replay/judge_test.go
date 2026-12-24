package main

import "testing"

func TestJudge(t *testing.T) {
	paid := map[string]int{"ok": 1, "twice": 2, "after": 1, "unrec": 1, "cancelled-twice": 2}
	got := judge([]Advance{
		{"ok", "paid", false},
		{"cancelled", "cancelled", true},
		{"twice", "paid", false},
		{"cancelled-twice", "paid", true},
		{"after", "paid", true},
		{"never", "requested", false},
		{"never-but-says-paid", "paid", false},
		{"unrec", "requested", false},
	}, func(id string) int { return paid[id] })
	want := Verdict{Twice: 2, Never: 2, AfterCancel: 1, Unrecorded: 1, Advances: 8}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestAffectedIsAboutOneInFive(t *testing.T) {
	n := 0
	for i := range 5000 {
		if affected(advanceID(i), 1) {
			n++
		}
	}
	if n < 850 || n > 1150 {
		t.Fatalf("%d of 5000 affected", n)
	}
}
