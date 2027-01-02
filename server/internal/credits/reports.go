// SPDX-License-Identifier: Apache-2.0

package credits

import (
	"slices"
	"time"
)

// Sides of a use between two accounts.
const (
	SideBuyer  = "buyer"  // whose request it was
	SideSeller = "seller" // whose device answered
)

// ReportReason is one thing a person can say about a use: a code and its words for people. There is no free text, so a
// report never carries what was sent or answered.
type ReportReason struct{ Code, Text string }

// ReportReasons are the reasons of each side, in the order the page shows them.
var ReportReasons = map[string][]ReportReason{
	SideBuyer: {
		{"unreadable", "The answer does not open"},
		{"incomplete", "The answer is empty or cut off"},
		{"wrong", "The answer is wrong"},
		{"harmful", "The answer is hateful or illegal"},
		{"misuse", "What I sent was misused"},
	},
	SideSeller: {
		{"illegal", "It asked for something illegal"},
		{"abusive", "It was hateful or threatening"},
		{"attack", "It tried to harm or overload my device"},
	},
}

// ReportText is a reason in words, "" when side does not have it.
func ReportText(side, code string) string {
	rs := ReportReasons[side]
	if i := slices.IndexFunc(rs, func(r ReportReason) bool { return r.Code == code }); i >= 0 {
		return rs[i].Text
	}
	return ""
}

// ReportsPerDay is how many uses one account can report per UTC day.
const ReportsPerDay = 20

// ReportedData is the data of credits.reported (event owner: who reported) and a row of the operator's list.
type ReportedData struct {
	Report    int64     `json:"report"` // rising, never used again
	Entry     int64     `json:"entry"`  // the reporter's entry
	Side      string    `json:"side"`   // the reporter's: buyer | seller
	Reason    string    `json:"reason"`
	Model     string    `json:"model"`
	SizeClass SizeClass `json:"sizeClass"`
	Amount    Micro     `json:"amount"` // what the buyer paid, or what the seller earned, by side
	Buyer     int64     `json:"buyer"`
	Seller    int64     `json:"seller"`
	Node      int64     `json:"node,omitempty"` // the device's key id
	Earn      int64     `json:"earn,omitempty"` // the seller's entry, which a reversal names
	At        time.Time `json:"at"`             // when it was reported
}
