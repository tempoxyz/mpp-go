---
github.com/tempoxyz/mpp-go: patch
---

Added `server.ChallengeRebuilder`: a method that opts in gets a retry Challenge built from its requests again without the Credential after it rejects one, as mppx's `rebuildChallengeOnFailure` does. A rebuild that fails or takes longer than 2 seconds falls back to the original Challenge.
