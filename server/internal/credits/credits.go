// SPDX-License-Identifier: Apache-2.0

// Package credits is the marketplace's unit of account: an amount of credits with exactly six
// decimal places, stored and computed as an integer number of micro-credits so sums never drift.
package credits

import (
	"encoding/json"
	"errors"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Micro is an amount in micro-credits (1 credit = 1 000 000 micro-credits).
type Micro int64

// Unit is one credit.
const Unit Micro = 1_000_000

// Max bounds every amount the API accepts (one billion credits), far below int64 overflow when summed.
const Max Micro = 1_000_000_000 * Unit

// ErrSyntax is returned for anything but a plain decimal with at most six decimal places.
var ErrSyntax = errors.New("credits: a decimal number with at most 6 decimal places, such as 0.0025")

// Parse reads "12", "0.5", "0.000001" (an optional leading "-"; no exponent, no more than six decimals).
func Parse(s string) (Micro, error) {
	s = strings.TrimSpace(s)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	whole, frac, dot := strings.Cut(s, ".")
	if whole == "" && frac == "" || len(frac) > 6 || (dot && frac == "") || len(whole) > 10 {
		return 0, ErrSyntax
	}
	if whole == "" {
		whole = "0"
	}
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, ErrSyntax
		}
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, ErrSyntax
	}
	f := int64(0)
	if frac != "" {
		f, _ = strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
	}
	m := Micro(w)*Unit + Micro(f)
	if m > Max {
		return 0, ErrSyntax
	}
	if neg {
		m = -m
	}
	return m, nil
}

// TwoDigits reports whether m has at most two digits that count: 12, 4.5, 0.03 and 100 do, 7.31 does not.
func (m Micro) TwoDigits() bool {
	for m != 0 && m%10 == 0 {
		m /= 10
	}
	return -100 < m && m < 100
}

// FromFloat converts a configured float (e.g. 0.0001) to micro-credits, rounding to the nearest micro-credit.
func FromFloat(f float64) Micro { return Micro(math.Round(f * float64(Unit))) }

// String formats the amount with up to six decimals and no trailing zeros ("0.0025", "12", "-1.5").
func (m Micro) String() string {
	sign := ""
	v := int64(m)
	if v < 0 {
		sign, v = "-", -v
	}
	whole, frac := v/int64(Unit), v%int64(Unit)
	if frac == 0 {
		return sign + strconv.FormatInt(whole, 10)
	}
	fs := strings.TrimRight(strconv.FormatInt(frac+int64(Unit), 10)[1:], "0")
	return sign + strconv.FormatInt(whole, 10) + "." + fs
}

// MarshalJSON writes the amount as a JSON number with exact decimals (0.0025, not 0.0025000000000000001).
func (m Micro) MarshalJSON() ([]byte, error) { return []byte(m.String()), nil }

// UnmarshalJSON accepts a JSON number or a string holding one.
func (m *Micro) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(b) > 0 && b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return ErrSyntax
		}
	}
	v, err := Parse(s)
	if err != nil {
		return err
	}
	*m = v
	return nil
}

// MulDiv returns m × num / den rounded toward zero (fees, shares); den must be positive. The product is computed
// in 128 bits, so m up to Max times a basis-point factor cannot overflow.
func (m Micro) MulDiv(num, den int64) Micro {
	neg := (m < 0) != (num < 0)
	hi, lo := bits.Mul64(absU(int64(m)), absU(num))
	if hi >= uint64(den) { // the quotient does not fit 64 bits
		panic("credits: MulDiv overflow")
	}
	q, _ := bits.Div64(hi, lo, uint64(den))
	if neg {
		return -Micro(q)
	}
	return Micro(q)
}

func absU(v int64) uint64 {
	if v < 0 {
		return uint64(-v)
	}
	return uint64(v)
}
