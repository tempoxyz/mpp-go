package chargeserver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/tempoxyz/mpp-go/pkg/tempo"
)

// The replay ledger keys are the formats mppx and earlier releases wrote, so
// data already in a Store keeps blocking replays.
func TestReplayLedgerKeysKeepStoredFormats(t *testing.T) {
	hash := " 0xAbC123 "
	require.Equal(t, tempo.ChargeStoreKey(hash), hashKey(hash).String())
	require.Equal(t, tempo.ChargeStoreKey("ABC"), hashKey("ABC").String(), "a hash without 0x gets it")
	require.Equal(t, tempo.ChargeProofStoreKey("Challenge_ID"), proofKey("Challenge_ID").String())
	require.Equal(t, tempo.ChargeSponsoredTransactionStoreKey("0xAbC"), sponsoredKey("0xAbC").String())
	require.Equal(t, tempo.ChargeZoneWithdrawalStoreKey("0xPoRtAl", "0xTaG"), zoneWithdrawalKey("0xPoRtAl", "0xTaG").String())
	require.Equal(t, tempo.ReplayKeyPrefix+"sponsor:Challenge_ID", legacySponsoredChallengeStoreKey("Challenge_ID"))
	require.Equal(t, legacySponsoredChallengeStoreKey("Challenge_ID"), legacySponsoredChallengeKey("Challenge_ID").String())

	settled := tempo.ReplayKeyPrefix + "settled:0xdeadbeef"
	require.Equal(t, settled+":used", settledUseKey(settled).String())
}
