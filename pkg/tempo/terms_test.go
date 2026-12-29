package tempo

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	termsCurrency  = "0x20c0000000000000000000000000000000000000"
	termsRecipient = "0x70997970c51812dc3a010c7d01b50e0d17dc79c8"
	termsSplit     = "0x3c44cdddb6a900fa2b585dd299e03d12fa4293bc"
)

func TestChargeRequestTerms(t *testing.T) {
	t.Parallel()
	request, err := ParseChargeRequest(map[string]any{
		"amount":    "1000000",
		"currency":  termsCurrency,
		"recipient": "0x" + "70997970C51812DC3A010C7D01B50E0D17DC79C8",
		"methodDetails": map[string]any{
			"splits": []any{map[string]any{"amount": "250000", "recipient": termsSplit}},
		},
	})
	require.NoError(t, err)

	terms, err := request.Terms()
	require.NoError(t, err)
	assert.Equal(t, "1000000", terms.Amount.String())
	assert.True(t, terms.Recipient.EqualString(termsRecipient))
	assert.True(t, terms.Currency.EqualString(termsCurrency))
	require.Len(t, terms.Splits, 1)
	assert.Equal(t, "250000", terms.Splits[0].Amount.String())

	transfers, err := terms.Transfers("0x" + "11")
	require.NoError(t, err)
	require.Len(t, transfers, 2)
	assert.Equal(t, "750000", transfers[0].Amount.String(), "the primary transfer is the total less the splits")
	assert.Equal(t, terms.Recipient, transfers[0].Recipient)
	assert.Equal(t, "0x11", transfers[0].Memo)
	assert.Equal(t, "250000", transfers[1].Amount.String())

	assert.False(t, request.IsZeroAmount())
	assert.True(t, ChargeRequest{Amount: "0"}.IsZeroAmount())
	assert.False(t, ChargeRequest{Amount: ""}.IsZeroAmount())
	assert.False(t, ChargeRequest{Amount: "abc"}.IsZeroAmount())
}

func TestChargeRequestTermsRejectsInvalidFields(t *testing.T) {
	t.Parallel()
	valid := ChargeRequest{Amount: "1", Currency: termsCurrency, Recipient: termsRecipient}
	_, err := valid.Terms()
	require.NoError(t, err)

	for name, mutate := range map[string]func(*ChargeRequest){
		"amount":          func(r *ChargeRequest) { r.Amount = "1.5" },
		"currency":        func(r *ChargeRequest) { r.Currency = "usd" },
		"recipient":       func(r *ChargeRequest) { r.Recipient = "" },
		"split amount":    func(r *ChargeRequest) { r.MethodDetails.Splits = []Split{{Amount: "-1", Recipient: termsSplit}} },
		"split recipient": func(r *ChargeRequest) { r.MethodDetails.Splits = []Split{{Amount: "1", Recipient: "x"}} },
	} {
		request := valid
		mutate(&request)
		_, err := request.Terms()
		assert.Error(t, err, name)
	}

	// Transfers reads no currency.
	_, err = ChargeRequest{Amount: "1", Recipient: termsRecipient}.Transfers("")
	assert.NoError(t, err)

	// Splits that exceed the total leave no primary transfer.
	over := valid
	over.MethodDetails.Splits = []Split{{Amount: "2", Recipient: termsSplit}}
	_, err = over.Transfers("")
	assert.Error(t, err)
}

func TestTransferCalldata(t *testing.T) {
	t.Parallel()
	request := ChargeRequest{Amount: "5", Currency: termsCurrency, Recipient: termsRecipient}
	transfers, err := request.Transfers("")
	require.NoError(t, err)
	data, err := transfers[0].Calldata()
	require.NoError(t, err)
	assert.Equal(t, EncodeTransfer(termsRecipient, transfers[0].Amount.Atomic()), data)

	memo := "0x" + "ab" + "00000000000000000000000000000000000000000000000000000000000000"[:62]
	withMemo, err := request.Transfers(memo)
	require.NoError(t, err)
	data, err = withMemo[0].Calldata()
	require.NoError(t, err)
	assert.Contains(t, data, memo[2:])

	_, err = Transfer{Amount: transfers[0].Amount, Recipient: transfers[0].Recipient, Memo: "0x01"}.Calldata()
	assert.Error(t, err, "a malformed memo is an error, not empty calldata")
}
