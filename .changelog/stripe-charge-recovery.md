---
github.com/tempoxyz/mpp-go: minor
---

Added `Config.Store` to the Stripe charge server, which records each Credential's charge so that sending the same Credential again after an unknown outcome recovers Stripe's result and pays for the request once. A recovered charge sent the `mpp_sdk` metadata its first create was sent with.
