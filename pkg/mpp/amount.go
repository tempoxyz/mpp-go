package mpp

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// Errors reported by Amount constructors and conversions. Match them with
// errors.Is.
var (
	// ErrInvalidAmount is wrapped by the error of an amount that is not a
	// non-negative integer (atomic) or plain decimal (display units).
	ErrInvalidAmount = errors.New("mpp: invalid amount")
	// ErrFractionalAmount is wrapped by the error of a decimal amount that
	// has more fractional digits than its decimals allow, which would
	// produce fractional base units.
	ErrFractionalAmount = errors.New("mpp: amount produces fractional base units")
	// ErrUnknownDecimals is returned when a conversion or formatting needs
	// the amount's decimals and it has none.
	ErrUnknownDecimals = errors.New("mpp: amount has no decimals")
	// ErrDecimalsMismatch is returned when arithmetic mixes amounts with
	// different known decimals.
	ErrDecimalsMismatch = errors.New("mpp: amounts have different decimals")
)

// Amount is a non-negative amount of a currency in atomic base units (a
// token's smallest unit, such as 1e-6 USDC or a cent). The wire format
// carries amounts as strings; an Amount is that string parsed once, with a
// big integer so 18-decimal token amounts never overflow, and never
// converted through a float.
//
// An Amount optionally knows its decimals, the number of fractional digits
// of the currency's display unit, which an explicit conversion
// (FloorToDecimals) and FormatDecimal need. Amounts are immutable values: the
// methods return new Amounts, and the zero Amount is zero with no decimals.
// Compare Amounts with Equal or Cmp, not ==, which compares pointers.
type Amount struct {
	atomic      *big.Int
	decimals    int
	hasDecimals bool
}

// ParseAtomic parses an atomic amount as the wire carries it: a non-empty
// string of ASCII digits, without sign, space, exponent or decimal point.
// Leading zeros are accepted and dropped by String.
func ParseAtomic(value string) (Amount, error) {
	if value == "" {
		return Amount{}, fmt.Errorf("%w: empty atomic amount", ErrInvalidAmount)
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return Amount{}, fmt.Errorf("%w: %q is not a string of ASCII digits", ErrInvalidAmount, value)
		}
	}
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return Amount{}, fmt.Errorf("%w: %q", ErrInvalidAmount, value)
	}
	return Amount{atomic: parsed}, nil
}

// NewAmount returns an Amount of value base units. It fails for a nil or
// negative value. It copies value.
func NewAmount(value *big.Int) (Amount, error) {
	if value == nil || value.Sign() < 0 {
		return Amount{}, fmt.Errorf("%w: %v is not a non-negative integer", ErrInvalidAmount, value)
	}
	return Amount{atomic: new(big.Int).Set(value)}, nil
}

// AmountFromUint64 returns an Amount of value base units.
func AmountFromUint64(value uint64) Amount {
	return Amount{atomic: new(big.Int).SetUint64(value)}
}

// AmountFromBytes returns the Amount of a big-endian unsigned integer, such
// as an ABI-encoded uint256.
func AmountFromBytes(value []byte) Amount {
	return Amount{atomic: new(big.Int).SetBytes(value)}
}

// ParseDecimal converts a display-unit decimal string to an Amount with the
// given decimals. For example, ParseDecimal("1.5", 6) is 1500000 base units
// with 6 decimals. It returns an error if value is empty, negative or not a
// plain decimal (digits with an optional single "."), if it would produce
// fractional base units (ErrFractionalAmount), or if decimals is negative.
// Surrounding whitespace is ignored.
func ParseDecimal(value string, decimals int) (Amount, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Amount{}, fmt.Errorf("mpp: empty value: %w", ErrInvalidAmount)
	}
	// Guard decimals before it is used to slice the fractional part: a negative
	// value would panic on fracPart[decimals:].
	if decimals < 0 {
		return Amount{}, fmt.Errorf("mpp: negative decimals: %d: %w", decimals, ErrInvalidAmount)
	}
	if strings.HasPrefix(value, "-") {
		return Amount{}, fmt.Errorf("mpp: negative value: %q: %w", value, ErrInvalidAmount)
	}

	// Split into integer and fractional parts via string manipulation
	// to avoid floating-point precision issues.
	intPart, fracPart := value, ""
	if dot := strings.IndexByte(value, '.'); dot >= 0 {
		intPart = value[:dot]
		fracPart = value[dot+1:]
	}
	// A bare "." carries no digits on either side of the separator. Without
	// this guard both parts pass the digit checks below and the value parses
	// as 0 instead of being rejected.
	if intPart == "" && fracPart == "" {
		return Amount{}, fmt.Errorf("mpp: invalid decimal value: %q: %w", value, ErrInvalidAmount)
	}
	if intPart == "" {
		intPart = "0"
	}
	for _, c := range intPart + fracPart {
		if c < '0' || c > '9' {
			return Amount{}, fmt.Errorf("mpp: invalid decimal value: %q: %w", value, ErrInvalidAmount)
		}
	}

	// If fractional digits exceed decimals, the extras must all be zero.
	if len(fracPart) > decimals {
		for _, c := range fracPart[decimals:] {
			if c != '0' {
				return Amount{}, fmt.Errorf("mpp: value %q with %d decimals produces fractional base units: %w", value, decimals, ErrFractionalAmount)
			}
		}
		fracPart = fracPart[:decimals]
	}
	fracPart += strings.Repeat("0", decimals-len(fracPart))

	parsed, ok := new(big.Int).SetString(intPart+fracPart, 10)
	if !ok {
		return Amount{}, fmt.Errorf("mpp: invalid decimal value: %q: %w", value, ErrInvalidAmount)
	}
	return Amount{atomic: parsed, decimals: decimals, hasDecimals: true}, nil
}

// WithDecimals returns a copy of a that knows its currency has decimals
// fractional digits. It does not change the atomic value. A negative
// decimals leaves a with none.
func (a Amount) WithDecimals(decimals int) Amount {
	if decimals < 0 {
		return Amount{atomic: a.atomic}
	}
	a.decimals, a.hasDecimals = decimals, true
	return a
}

// Decimals returns the amount's decimals and whether they are known.
func (a Amount) Decimals() (int, bool) { return a.decimals, a.hasDecimals }

// Atomic returns the amount in base units as a new big integer.
func (a Amount) Atomic() *big.Int {
	if a.atomic == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(a.atomic)
}

// String returns the amount in base units as the wire carries it: base-10
// ASCII digits without leading zeros.
func (a Amount) String() string {
	if a.atomic == nil {
		return "0"
	}
	return a.atomic.String()
}

// Sign returns 0 for a zero amount and 1 otherwise.
func (a Amount) Sign() int {
	if a.atomic == nil {
		return 0
	}
	return a.atomic.Sign()
}

// Int64 returns the amount in base units as an int64, and false when it does
// not fit, as for an API that takes 64-bit minor units.
func (a Amount) Int64() (int64, bool) {
	value := a.view()
	return value.Int64(), value.IsInt64()
}

// IsZero reports whether the amount is zero.
func (a Amount) IsZero() bool { return a.Sign() == 0 }

// Cmp compares the atomic values of a and b: -1, 0 or 1. It does not look
// at decimals.
func (a Amount) Cmp(b Amount) int {
	return a.view().Cmp(b.view())
}

// Equal reports whether a and b are the same number of base units.
func (a Amount) Equal(b Amount) bool { return a.Cmp(b) == 0 }

// Add returns a plus b. When both know their decimals they must match
// (ErrDecimalsMismatch); the sum keeps whichever decimals are known.
func (a Amount) Add(b Amount) (Amount, error) {
	shared, err := a.sharedDecimals(b)
	if err != nil {
		return Amount{}, err
	}
	sum := Amount{atomic: new(big.Int).Add(a.view(), b.view())}
	return sum.withShared(shared), nil
}

// Sub returns a minus b. It fails when b exceeds a, since an Amount is never
// negative, and under the conditions of Add.
func (a Amount) Sub(b Amount) (Amount, error) {
	shared, err := a.sharedDecimals(b)
	if err != nil {
		return Amount{}, err
	}
	diff := new(big.Int).Sub(a.view(), b.view())
	if diff.Sign() < 0 {
		return Amount{}, fmt.Errorf("%w: %s minus %s is negative", ErrInvalidAmount, a, b)
	}
	return Amount{atomic: diff}.withShared(shared), nil
}

// FloorToDecimals converts the amount to another unit scale, the amount of
// the same currency value with the given decimals, and rounds toward zero:
// 14999 base units at 6 decimals is 1 base unit at 2 decimals (1 cent), never 2.
// Converting to more decimals is exact. It requires the amount's decimals
// (ErrUnknownDecimals), and the result carries the new ones.
func (a Amount) FloorToDecimals(decimals int) (Amount, error) {
	from, ok := a.Decimals()
	if !ok {
		return Amount{}, ErrUnknownDecimals
	}
	if decimals < 0 {
		return Amount{}, fmt.Errorf("%w: negative decimals: %d", ErrInvalidAmount, decimals)
	}
	value := a.view()
	switch {
	case decimals > from:
		value = new(big.Int).Mul(value, pow10(decimals-from))
	case decimals < from:
		// Quo truncates toward zero, which is the floor of a non-negative value.
		value = new(big.Int).Quo(value, pow10(from-decimals))
	default:
		value = new(big.Int).Set(value)
	}
	return Amount{atomic: value, decimals: decimals, hasDecimals: true}, nil
}

// FormatDecimal returns the amount in display units: base units divided by
// 10^decimals, without trailing fractional zeros ("0.5", "2"). It requires
// the amount's decimals (ErrUnknownDecimals).
func (a Amount) FormatDecimal() (string, error) {
	decimals, ok := a.Decimals()
	if !ok {
		return "", ErrUnknownDecimals
	}
	digits := a.String()
	if decimals == 0 {
		return digits, nil
	}
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	whole, frac := digits[:len(digits)-decimals], strings.TrimRight(digits[len(digits)-decimals:], "0")
	if frac == "" {
		return whole, nil
	}
	return whole + "." + frac, nil
}

// view returns the underlying big integer without copying; callers must not
// modify it.
func (a Amount) view() *big.Int {
	if a.atomic == nil {
		return new(big.Int)
	}
	return a.atomic
}

type sharedDecimals struct {
	value int
	known bool
}

func (a Amount) sharedDecimals(b Amount) (sharedDecimals, error) {
	switch {
	case a.hasDecimals && b.hasDecimals && a.decimals != b.decimals:
		return sharedDecimals{}, fmt.Errorf("%w: %d and %d", ErrDecimalsMismatch, a.decimals, b.decimals)
	case a.hasDecimals:
		return sharedDecimals{a.decimals, true}, nil
	default:
		return sharedDecimals{b.decimals, b.hasDecimals}, nil
	}
}

func (a Amount) withShared(d sharedDecimals) Amount {
	a.decimals, a.hasDecimals = d.value, d.known
	return a
}

func pow10(exponent int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exponent)), nil)
}
