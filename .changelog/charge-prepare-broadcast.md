---
github.com/tempoxyz/mpp-go: minor
---

Added `PrepareBroadcast` and `SimulateBeforeBroadcast` to the Tempo charge server, to receive a transaction's exact final bytes before broadcast and to skip pre-broadcast simulations of payer-funded transactions (sponsored transactions always simulate). A reverted receipt for the final transaction now fails with `Details["revertedTransaction"]` set to its hash.
