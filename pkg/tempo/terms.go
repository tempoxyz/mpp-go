package tempo

import (
	"fmt"

	"github.com/tempoxyz/mpp-go/pkg/mpp"
)

// Transfer is one TIP-20 transfer of a charge: an amount to a recipient with
// an optional 32-byte hex memo.
type Transfer struct {
	// Amount is the transfer's amount in base units.
	Amount mpp.Amount
	// Recipient is the payee.
	Recipient Address
	// Memo is the transfer's memo, empty for none.
	Memo string
}

// ChargeTerms is a ChargeRequest's amount and addresses parsed into typed
// values. The wire format and the ChargeRequest string fields stay as they
// are; Terms reads them once so the payment paths compare and encode typed
// values instead of re-parsing strings.
type ChargeTerms struct {
	// Amount is the total amount in base units, splits included.
	Amount mpp.Amount
	// Currency is the token address.
	Currency Address
	// Recipient is the primary payee.
	Recipient Address
	// Splits are the additional transfers, in request order.
	Splits []Transfer
}

// Terms parses the request's amount, currency, recipient and splits. It fails
// when one is not an atomic integer or a 20-byte hex address, which a request
// from ParseChargeRequest or NormalizeChargeRequest never is.
func (r ChargeRequest) Terms() (ChargeTerms, error) {
	terms, err := r.parseTerms()
	if err != nil {
		return ChargeTerms{}, err
	}
	terms.Currency, err = ParseAddress(r.Currency)
	if err != nil {
		return ChargeTerms{}, fmt.Errorf("tempo: currency: %w", err)
	}
	return terms, nil
}

// Transfers returns the transfers the request makes, as ChargeTerms.Transfers
// does, without reading its currency.
func (r ChargeRequest) Transfers(primaryMemo string) ([]Transfer, error) {
	terms, err := r.parseTerms()
	if err != nil {
		return nil, err
	}
	return terms.Transfers(primaryMemo)
}

// parseTerms reads everything Terms does except the currency.
func (r ChargeRequest) parseTerms() (ChargeTerms, error) {
	amount, err := mpp.ParseAtomic(r.Amount)
	if err != nil {
		return ChargeTerms{}, fmt.Errorf("tempo: amount: %w", err)
	}
	recipient, err := ParseAddress(r.Recipient)
	if err != nil {
		return ChargeTerms{}, fmt.Errorf("tempo: recipient: %w", err)
	}
	terms := ChargeTerms{Amount: amount, Recipient: recipient}
	if len(r.MethodDetails.Splits) > 0 {
		terms.Splits = make([]Transfer, 0, len(r.MethodDetails.Splits))
	}
	for _, split := range r.MethodDetails.Splits {
		splitAmount, err := mpp.ParseAtomic(split.Amount)
		if err != nil {
			return ChargeTerms{}, fmt.Errorf("tempo: split amount: %w", err)
		}
		splitRecipient, err := ParseAddress(split.Recipient)
		if err != nil {
			return ChargeTerms{}, fmt.Errorf("tempo: split recipient: %w", err)
		}
		terms.Splits = append(terms.Splits, Transfer{Amount: splitAmount, Recipient: splitRecipient, Memo: split.Memo})
	}
	return terms, nil
}

// IsZeroAmount reports whether the request's amount is a valid zero, which
// only a proof credential satisfies. An amount that is not an atomic integer
// is not zero.
func (r ChargeRequest) IsZeroAmount() bool {
	amount, err := mpp.ParseAtomic(r.Amount)
	return err == nil && amount.IsZero()
}

// Transfers returns the transfers the charge makes, the primary first and
// then each split in request order. The primary transfer carries the total
// minus the splits and primaryMemo. It fails when the splits exceed the
// total.
func (t ChargeTerms) Transfers(primaryMemo string) ([]Transfer, error) {
	primary := t.Amount
	for _, split := range t.Splits {
		var err error
		if primary, err = primary.Sub(split.Amount); err != nil {
			return nil, fmt.Errorf("tempo: splits exceed the total amount: %w", err)
		}
	}
	transfers := make([]Transfer, 0, len(t.Splits)+1)
	transfers = append(transfers, Transfer{Amount: primary, Recipient: t.Recipient, Memo: primaryMemo})
	return append(transfers, t.Splits...), nil
}

// Calldata returns the TIP-20 calldata that makes the transfer: a plain
// transfer, or a transferWithMemo when the transfer has a memo.
func (t Transfer) Calldata() (string, error) {
	if t.Memo != "" {
		return EncodeTransferWithMemo(t.Recipient.String(), t.Amount.Atomic(), t.Memo)
	}
	return EncodeTransfer(t.Recipient.String(), t.Amount.Atomic()), nil
}
