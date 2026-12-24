package main

import "github.com/shanurwan/pg-pressure-lab/standin-drill/internal/fast"

// Mode is how the issuer decides whether a message was already handled.
type Mode string

const (
	// None books every message it receives.
	None Mode = "none"
	// TIDOnly treats a transaction id as unique across all cards.
	TIDOnly Mode = "tid-only"
	// SkipIfProcessed recognises resends by RID, and ignores an advice whose
	// original was already handled.
	SkipIfProcessed Mode = "skip-if-processed"
	// FinalOutcome also remembers the original's RID when the advice comes first,
	// and moves the account to whatever the card network was told.
	FinalOutcome Mode = "final-outcome"
)

func validMode(m Mode) bool {
	return m == None || m == TIDOnly || m == SkipIfProcessed || m == FinalOutcome
}

// adviceEffect returns the money to take (positive) or give back (negative) for
// an advice. original is the DE39 the issuer gave the authorisation, or "" if it
// has not seen it.
func adviceEffect(m Mode, original, network string, amount fast.Cents) fast.Cents {
	approved := network == fast.Approved
	switch {
	case original != "" && (m == SkipIfProcessed || m == TIDOnly):
		return 0
	case m == FinalOutcome && original == fast.Approved && !approved:
		return -amount
	case m == FinalOutcome && original == fast.Approved:
		return 0
	case approved:
		return amount
	}
	return 0
}
