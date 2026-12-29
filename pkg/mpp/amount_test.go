package mpp

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAtomic(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"0":    "0",
		"1":    "1",
		"007":  "7",
		"1000": "1000",
		// Beyond uint64, as 18-decimal tokens need.
		"340282366920938463463374607431768211456": "340282366920938463463374607431768211456",
	} {
		got, err := ParseAtomic(value)
		require.NoError(t, err, value)
		assert.Equal(t, want, got.String(), value)
		_, hasDecimals := got.Decimals()
		assert.False(t, hasDecimals, value)
	}
	for _, value := range []string{"", " 1", "1 ", "-1", "+1", "1.0", "1e3", "0x10", "1_0", "\u0661", "１", "abc"} {
		_, err := ParseAtomic(value)
		assert.ErrorIs(t, err, ErrInvalidAmount, "%q", value)
	}
}

func TestAmountZeroValue(t *testing.T) {
	t.Parallel()
	var zero Amount
	assert.True(t, zero.IsZero())
	assert.Equal(t, "0", zero.String())
	assert.Equal(t, 0, zero.Sign())
	assert.Equal(t, 0, zero.Atomic().Sign())
	assert.True(t, zero.Equal(AmountFromUint64(0)))
}

func TestNewAmount(t *testing.T) {
	t.Parallel()
	source := big.NewInt(42)
	amount, err := NewAmount(source)
	require.NoError(t, err)
	source.SetInt64(7)
	assert.Equal(t, "42", amount.String(), "NewAmount copies its input")

	// Atomic returns a copy too.
	amount.Atomic().SetInt64(9)
	assert.Equal(t, "42", amount.String())

	_, err = NewAmount(nil)
	assert.ErrorIs(t, err, ErrInvalidAmount)
	_, err = NewAmount(big.NewInt(-1))
	assert.ErrorIs(t, err, ErrInvalidAmount)
}

func TestParseDecimalKeepsDecimals(t *testing.T) {
	t.Parallel()
	amount, err := ParseDecimal("1.5", 6)
	require.NoError(t, err)
	assert.Equal(t, "1500000", amount.String())
	decimals, ok := amount.Decimals()
	assert.True(t, ok)
	assert.Equal(t, 6, decimals)

	_, err = ParseDecimal("0.0000001", 6)
	assert.ErrorIs(t, err, ErrFractionalAmount)
	for _, value := range []string{"", ".", "-1", "1.2.3", "1e3", "abc"} {
		_, err = ParseDecimal(value, 6)
		assert.ErrorIs(t, err, ErrInvalidAmount, "%q", value)
	}
	_, err = ParseDecimal("1", -1)
	assert.ErrorIs(t, err, ErrInvalidAmount)
}

// TestAmountFloorToDecimals is the regression for rounding raw units to a
// coarser unit: a conversion floors and never rounds up, as in
// wevm/mppx#899, where 14999 raw units of a 6-decimal token were recorded as
// 1 cent, not 2, so a payment was never recorded as more than it paid.
func TestAmountFloorToDecimals(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		raw         string
		fromDecimal int
		toDecimal   int
		want        string
	}{
		{"14999", 6, 2, "1"},
		{"15000", 6, 2, "1"},
		{"19999", 6, 2, "1"},
		{"20000", 6, 2, "2"},
		{"9999", 6, 2, "0"},
		{"0", 6, 2, "0"},
		{"1500000", 6, 2, "150"},
		{"123456789", 9, 0, "0"},
		{"1999999999", 9, 0, "1"},
		// Scaling up is exact.
		{"150", 2, 6, "1500000"},
		{"5", 0, 3, "5000"},
		// The same scale is unchanged.
		{"14999", 6, 6, "14999"},
		// Beyond int64.
		{"340282366920938463463374607431768211455", 18, 2, "34028236692093846346337"},
	} {
		amount, err := ParseAtomic(tt.raw)
		require.NoError(t, err)
		converted, err := amount.WithDecimals(tt.fromDecimal).FloorToDecimals(tt.toDecimal)
		require.NoError(t, err, tt.raw)
		assert.Equal(t, tt.want, converted.String(), "%s raw units at %d decimals to %d", tt.raw, tt.fromDecimal, tt.toDecimal)
		decimals, ok := converted.Decimals()
		assert.True(t, ok)
		assert.Equal(t, tt.toDecimal, decimals)
		assert.Equal(t, tt.raw, amount.String(), "the source is unchanged")
	}
}

func TestAmountFloorToDecimalsNeedsDecimals(t *testing.T) {
	t.Parallel()
	amount, err := ParseAtomic("14999")
	require.NoError(t, err)
	_, err = amount.FloorToDecimals(2)
	assert.ErrorIs(t, err, ErrUnknownDecimals)
	_, err = amount.WithDecimals(6).FloorToDecimals(-1)
	assert.ErrorIs(t, err, ErrInvalidAmount)
	_, err = amount.FormatDecimal()
	assert.ErrorIs(t, err, ErrUnknownDecimals)
}

func TestAmountFormatDecimal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		atomic   int64
		decimals int
		want     string
	}{
		{500_000, 6, "0.5"},
		{1, 6, "0.000001"},
		{1_500_000, 6, "1.5"},
		{2_000_000, 6, "2"},
		{0, 6, "0"},
		{123, 0, "123"},
	} {
		amount, err := NewAmount(big.NewInt(tt.atomic))
		require.NoError(t, err)
		got, err := amount.WithDecimals(tt.decimals).FormatDecimal()
		require.NoError(t, err)
		assert.Equal(t, tt.want, got, "%d with %d decimals", tt.atomic, tt.decimals)
	}
}

func TestAmountArithmetic(t *testing.T) {
	t.Parallel()
	a, b := AmountFromUint64(1000), AmountFromUint64(250)
	sum, err := a.Add(b)
	require.NoError(t, err)
	assert.Equal(t, "1250", sum.String())
	diff, err := a.Sub(b)
	require.NoError(t, err)
	assert.Equal(t, "750", diff.String())
	assert.Equal(t, 1, a.Cmp(b))
	assert.False(t, a.Equal(b))

	_, err = b.Sub(a)
	assert.ErrorIs(t, err, ErrInvalidAmount, "an Amount is never negative")

	// Known decimals must agree; one side may be unknown.
	_, err = a.WithDecimals(6).Add(b.WithDecimals(2))
	assert.ErrorIs(t, err, ErrDecimalsMismatch)
	sum, err = a.WithDecimals(6).Add(b)
	require.NoError(t, err)
	decimals, ok := sum.Decimals()
	assert.True(t, ok)
	assert.Equal(t, 6, decimals)

	units, fits := a.Int64()
	assert.True(t, fits)
	assert.EqualValues(t, 1000, units)
	huge, err := ParseAtomic("9223372036854775808")
	require.NoError(t, err)
	_, fits = huge.Int64()
	assert.False(t, fits)
}

func TestAmountFromBytes(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "256", AmountFromBytes([]byte{1, 0}).String())
	assert.True(t, AmountFromBytes(nil).IsZero())
}
