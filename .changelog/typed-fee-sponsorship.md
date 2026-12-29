---
github.com/tempoxyz/mpp-go: minor
---

Added `Sponsorship` to the Tempo server `Config` and `IntentConfig`: one typed value that holds a `FeePayer` (`LocalKeyFeePayer`, `SignerFeePayer`, `URLFeePayer` or `*HostedFeePayer`) with the allowed fee tokens and sponsorship policy, so a local signer and a hosted service can no longer be combined. Added `Config.Validate` and `Sponsorship.Validate`, which `New` and `NewIntent` run. The flat `FeePayerSigner`, `FeePayerPrivateKey`, `FeePayerURL`, `HostedFeePayer`, `AllowedFeeTokens`, `FeePayerPolicy` and `FeeToken` fields are deprecated, still work and map onto `Sponsorship`; setting any of them together with `Sponsorship` is an error.
