package value

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Numbers are exact decimals held as big.Rat values whose denominators have
// no prime factors other than 2 and 5, so every number has a finite decimal
// form. That form is canonical: an optional minus sign, the integer digits
// and, for non-integers, a point and the fraction digits without trailing
// zeros. There is no exponent, NaN or infinity.

// Limits on numbers, so that input such as 1e999999999 can't make the
// parser build enormous integers. Both a number's spelling and its
// canonical form must fit in maxNumberLen characters.
const (
	maxNumberLen      = 1024
	maxNumberExponent = 1024
)

var decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// ParseNumberVal parses a decimal number in JSON syntax, such as 42, -0.5
// or 1.5e3.
func ParseNumberVal(s string) (Value, error) {
	r, err := parseDecimal(s)
	if err != nil {
		return Value{}, err
	}
	return Value{ty: Number, v: r}, nil
}

// MustParseNumberVal is like ParseNumberVal but panics if s is invalid. It
// is meant for constants in code and tests.
func MustParseNumberVal(s string) Value {
	v, err := ParseNumberVal(s)
	if err != nil {
		panic(err)
	}
	return v
}

// NumberIntVal returns the number i.
func NumberIntVal(i int64) Value {
	return Value{ty: Number, v: new(big.Rat).SetInt64(i)}
}

// NumberFloatVal returns the number f, using the shortest decimal that
// reads back as f, which is how JSON prints floats: 0.1 rather than the
// binary fraction nearest to it. It panics if f is NaN or infinite.
func NumberFloatVal(f float64) Value {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		panic(fmt.Sprintf("value: number %v is not finite", f))
	}
	r, err := parseDecimal(strconv.FormatFloat(f, 'g', -1, 64))
	if err != nil {
		panic(err) // FormatFloat output is always valid within the limits
	}
	return Value{ty: Number, v: r}
}

func parseDecimal(s string) (*big.Rat, error) {
	if len(s) > maxNumberLen {
		return nil, fmt.Errorf("value: number longer than %d characters", maxNumberLen)
	}
	m := decimalPattern.FindStringSubmatch(s)
	if m == nil {
		return nil, fmt.Errorf("value: invalid number %q", s)
	}
	if m[3] != "" {
		exp, err := strconv.Atoi(strings.TrimLeft(m[3][1:], "+"))
		if err != nil || exp > maxNumberExponent || exp < -maxNumberExponent {
			return nil, fmt.Errorf("value: number %q has an exponent outside ±%d", s, maxNumberExponent)
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, fmt.Errorf("value: invalid number %q", s)
	}
	if err := checkCanonicalLen(r); err != nil {
		return nil, err
	}
	return r, nil
}

// checkCanonicalLen rejects numbers whose canonical form is too long to
// decode again: a short spelling such as 1e1000 can expand past the limit.
func checkCanonicalLen(r *big.Rat) error {
	if n := len(formatDecimal(r)); n > maxNumberLen {
		return fmt.Errorf("value: number has %d characters in canonical form, more than %d", n, maxNumberLen)
	}
	return nil
}

var (
	bigFive = big.NewInt(5)
	bigTen  = big.NewInt(10)
)

// formatDecimal returns the canonical decimal form of r.
func formatDecimal(r *big.Rat) string {
	if r.IsInt() {
		return r.Num().String()
	}
	den := new(big.Int).Set(r.Denom())
	twos := den.TrailingZeroBits()
	den.Rsh(den, twos)
	fives := uint(0)
	q, m := new(big.Int), new(big.Int)
	for {
		q.QuoRem(den, bigFive, m)
		if m.Sign() != 0 {
			break
		}
		den.Set(q)
		fives++
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		// Unreachable through this package's constructors.
		panic("value: number has no finite decimal form")
	}
	digits := max(twos, fives)
	// scaled = |num| * 10^digits / denom, an exact integer.
	scaled := new(big.Int).Abs(r.Num())
	scaled.Mul(scaled, new(big.Int).Exp(bigTen, big.NewInt(int64(digits)), nil))
	scaled.Quo(scaled, r.Denom())
	s := scaled.String()
	if pad := int(digits) + 1 - len(s); pad > 0 {
		s = strings.Repeat("0", pad) + s
	}
	point := len(s) - int(digits)
	out := s[:point] + "." + s[point:]
	if r.Sign() < 0 {
		out = "-" + out
	}
	return out
}

// AsBigRat returns a copy of a known number's exact value.
func (v Value) AsBigRat() *big.Rat {
	v.mustBeKnown(KindNumber)
	return new(big.Rat).Set(v.v.(*big.Rat))
}

// AsInt64 returns a known number as an int64, and false if it is not an
// integer or doesn't fit.
func (v Value) AsInt64() (int64, bool) {
	v.mustBeKnown(KindNumber)
	r := v.v.(*big.Rat)
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	return r.Num().Int64(), true
}

// AsFloat64 returns the float64 nearest to a known number.
func (v Value) AsFloat64() float64 {
	v.mustBeKnown(KindNumber)
	f, _ := v.v.(*big.Rat).Float64()
	return f
}

// NumberString returns a known number's canonical decimal form.
func (v Value) NumberString() string {
	v.mustBeKnown(KindNumber)
	return formatDecimal(v.v.(*big.Rat))
}

var errNotFinite = errors.New("value: number has no finite decimal form")

// numberFromRat accepts a big.Rat only if it has a finite decimal form.
func numberFromRat(r *big.Rat) (Value, error) {
	den := new(big.Int).Set(r.Denom())
	den.Rsh(den, den.TrailingZeroBits())
	m := new(big.Int)
	for den.Cmp(big.NewInt(1)) != 0 {
		q := new(big.Int)
		q.QuoRem(den, bigFive, m)
		if m.Sign() != 0 {
			return Value{}, errNotFinite
		}
		den = q
	}
	if err := checkCanonicalLen(r); err != nil {
		return Value{}, err
	}
	return Value{ty: Number, v: new(big.Rat).Set(r)}, nil
}
