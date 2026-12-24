package main

// Advance is what the app's own database says about one advance.
type Advance struct {
	ID        string
	Status    string
	Cancelled bool // the worker was told the cancellation went through
}

// Verdict counts advances where the money and the records disagree.
type Verdict struct {
	Twice       int `json:"paid_twice"`
	Never       int `json:"never_paid"`
	AfterCancel int `json:"paid_after_cancel"`
	Unrecorded  int `json:"paid_not_recorded"`
	Advances    int `json:"advances"`
	Affected    int `json:"affected"`
}

func (v Verdict) Wrong() int { return v.Twice + v.Never + v.AfterCancel + v.Unrecorded }

func judge(as []Advance, paid func(string) int) Verdict {
	v := Verdict{Advances: len(as)}
	for _, a := range as {
		n := paid(a.ID)
		switch {
		case n > 1:
			v.Twice++
		case n == 1 && a.Cancelled:
			v.AfterCancel++
		case n == 0 && !a.Cancelled:
			v.Never++
		case n == 1 && a.Status != "paid":
			v.Unrecorded++
		}
	}
	return v
}
