package tempo

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

// ErrInvalidAddress is wrapped by the error of a string that is not a
// 20-byte hex address.
var ErrInvalidAddress = errors.New("tempo: invalid address")

// Address is a validated 20-byte EVM address, such as a TIP-20 token or a
// recipient. The wire format carries addresses as strings in any letter case;
// an Address is that string parsed once, so two spellings of one address
// compare equal with Equal, and String is always the EIP-55 checksummed form
// the SDK puts in Challenges. The zero Address is the zero address.
// Addresses are comparable with ==.
type Address struct {
	address common.Address
}

// ParseAddress parses a hex address of 40 digits in any letter case, with or
// without the 0x prefix, as go-ethereum's common.IsHexAddress accepts it.
func ParseAddress(value string) (Address, error) {
	if !common.IsHexAddress(value) {
		return Address{}, fmt.Errorf("%w: %q must be a 20-byte hex address", ErrInvalidAddress, value)
	}
	return Address{address: common.HexToAddress(value)}, nil
}

// AddressFromCommon returns the Address of a go-ethereum address.
func AddressFromCommon(address common.Address) Address {
	return Address{address: address}
}

// AddressFromTopic returns the address an indexed log topic holds in its
// low 20 bytes. It reports false for a topic shorter than an address or with
// non-hex digits there.
func AddressFromTopic(topic string) (Address, bool) {
	topic = strings.TrimPrefix(strings.ToLower(topic), "0x")
	if len(topic) < 40 {
		return Address{}, false
	}
	parsed, err := ParseAddress(topic[len(topic)-40:])
	return parsed, err == nil
}

// Common returns the go-ethereum form of the address.
func (a Address) Common() common.Address { return a.address }

// String returns the EIP-55 checksummed 0x-prefixed form.
func (a Address) String() string { return a.address.Hex() }

// IsZero reports whether the address is the zero address.
func (a Address) IsZero() bool { return a.address == (common.Address{}) }

// Equal reports whether a and b are the same address.
func (a Address) Equal(b Address) bool { return a.address == b.address }

// EqualString reports whether value is a valid spelling of a, ignoring letter
// case and the 0x prefix. An invalid value is never equal.
func (a Address) EqualString(value string) bool {
	other, err := ParseAddress(value)
	return err == nil && a.Equal(other)
}

// MarshalText implements encoding.TextMarshaler with the checksummed form.
func (a Address) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (a *Address) UnmarshalText(text []byte) error {
	parsed, err := ParseAddress(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}
