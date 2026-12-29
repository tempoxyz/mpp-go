package tempo

import (
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAddress(t *testing.T) {
	t.Parallel()
	const lower = "0x70997970c51812dc3a010c7d01b50e0d17dc79c8"
	checksummed := common.HexToAddress(lower).Hex()

	for _, spelling := range []string{lower, checksummed, "0x" + strings.ToUpper(lower[2:]), lower[2:]} {
		address, err := ParseAddress(spelling)
		require.NoError(t, err, spelling)
		assert.Equal(t, checksummed, address.String(), spelling)
		assert.True(t, address.EqualString(spelling), spelling)
	}

	first, err := ParseAddress(lower)
	require.NoError(t, err)
	second, err := ParseAddress(strings.ToUpper(lower[2:]))
	require.NoError(t, err)
	assert.True(t, first.Equal(second))
	assert.True(t, first == second, "Addresses compare with ==")
	assert.False(t, first.IsZero())
	assert.Equal(t, common.HexToAddress(lower), first.Common())

	for _, invalid := range []string{"", "0x", "0x1234", lower + "00", "0x" + strings.Repeat("g", 40), " " + lower} {
		_, err := ParseAddress(invalid)
		assert.ErrorIs(t, err, ErrInvalidAddress, "%q", invalid)
		assert.False(t, first.EqualString(invalid), "%q", invalid)
	}
}

func TestAddressText(t *testing.T) {
	t.Parallel()
	var address Address
	require.NoError(t, address.UnmarshalText([]byte("0x70997970c51812dc3a010c7d01b50e0d17dc79c8")))
	text, err := address.MarshalText()
	require.NoError(t, err)
	assert.Equal(t, "0x70997970C51812dc3A010C7d01b50e0d17dc79C8", string(text))
	assert.Error(t, address.UnmarshalText([]byte("nope")))
	assert.True(t, Address{}.IsZero())
}

func TestAddressFromTopic(t *testing.T) {
	t.Parallel()
	recipient := common.HexToAddress("0x70997970c51812dc3a010c7d01b50e0d17dc79c8")
	address, ok := AddressFromTopic("0x" + strings.Repeat("0", 24) + recipient.Hex()[2:])
	assert.True(t, ok)
	assert.Equal(t, recipient, address.Common())
	for _, topic := range []string{"", "0x1234", "0x" + strings.Repeat("0", 24) + strings.Repeat("z", 40)} {
		_, ok := AddressFromTopic(topic)
		assert.False(t, ok, topic)
	}
}
