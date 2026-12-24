// Package fast holds the messages exchanged between the card processor and the
// issuer: the live authorisation (0100), and the advice (0120) that reports what
// the processor decided while the issuer was silent.
package fast

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Cents is an amount in minor units. It travels as a decimal number (12.34).
type Cents int64

func (c Cents) String() string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

func (c Cents) MarshalJSON() ([]byte, error) { return []byte(c.String()), nil }

func (c *Cents) UnmarshalJSON(b []byte) error {
	f, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	if err != nil {
		return fmt.Errorf("amount %s: %w", b, err)
	}
	*c = Cents(math.Round(f * 100))
	return nil
}

const (
	Auth   = "0100"
	Advice = "0120"

	Approved     = "00"
	Declined     = "05"
	Insufficient = "51"
)

// Request is an authorisation or an advice.
//
// TID names the purchase and is unique only within one card token. RID names one
// message; a resend carries the same RID. An advice has its own RID, and
// OriginalRID points at the authorisation that got no answer in time.
type Request struct {
	MessageType string `json:"Message_Type"`
	Token       string `json:"Token"`
	TID         string `json:"TID"`
	RID         string `json:"RID"`
	OriginalRID string `json:"Original_RID,omitempty"`
	Amount      Cents  `json:"Transaction_Amount"`
	// Decision is set on advices: what the card network was told.
	Decision string `json:"Processor_Decision_Code,omitempty"`
}

// Response answers either message. Shadow lists the balance the processor may use
// when it has to decide alone.
type Response struct {
	TID    string  `json:"TID"`
	RID    string  `json:"RID"`
	DE39   string  `json:"DE39"`
	Shadow *Shadow `json:"SHADOW,omitempty"`
}

type Shadow struct {
	Balances []Balance `json:"balances"`
}

// Balance follows the sign rule available = actual + blocked, so blocked is
// zero or negative.
type Balance struct {
	Actual   Cents  `json:"actual"`
	Blocked  Cents  `json:"blocked"`
	Currency string `json:"currency"`
}

func (b Balance) Available() Cents { return b.Actual + b.Blocked }

// The types below are the drill's own hooks, not part of the card protocol.

type Account struct {
	Token   string `json:"token"`
	Actual  Cents  `json:"actual"`
	Blocked Cents  `json:"blocked"` // held funds, zero or positive
}

// Posting is one movement on a customer's account. Positive takes money.
type Posting struct {
	Token  string `json:"token"`
	TID    string `json:"tid"`
	Amount Cents  `json:"amount"`
}

type State struct {
	Accounts []Account `json:"accounts"`
	Postings []Posting `json:"postings"`
}
