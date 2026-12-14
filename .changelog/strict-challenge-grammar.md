---
github.com/tempoxyz/mpp-go: patch
---

Challenge parsing now rejects quoted values containing control characters and a Payment scheme followed by anything but a space, matching mppx. Formatting a challenge with control characters now fails.
