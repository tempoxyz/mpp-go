package mpp

import "math/big"

// ParseAmount converts a human-readable decimal string to base units. For
// example, ParseAmount("1.5", 6) returns 1500000. The result is unbounded,
// so 18-decimal token amounts do not overflow. It returns an error if value
// is empty, negative or not a plain decimal (digits with an optional single
// "."), if it would produce fractional base units, or if decimals is
// negative.
//
// ParseDecimal returns the same value as an Amount that remembers its
// decimals.
func ParseAmount(value string, decimals int) (*big.Int, error) {
	amount, err := ParseDecimal(value, decimals)
	if err != nil {
		return nil, err
	}
	return amount.Atomic(), nil
}
