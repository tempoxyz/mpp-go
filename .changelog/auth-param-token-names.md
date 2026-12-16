---
github.com/tempoxyz/mpp-go: patch
---

`ParseChallenge` read auth-param names as tokens (RFC 9110 `1*tchar`), so a Payment Challenge with an extension auth-param whose name contains a tchar such as `.` or `~` parsed instead of failing, as in mppx.
