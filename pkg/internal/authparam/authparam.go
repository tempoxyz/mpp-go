// Package authparam is the one tokenizer for the HTTP header lists the SDK
// parses: WWW-Authenticate challenges, Authorization credentials and
// Accept-Payment entries (Payment-Receipt holds one base64url value, with
// nothing to tokenize). It implements the RFC 9110 grammar they share: token,
// quoted-string with quoted-pair, token68, auth-param lists and OWS.
//
// Every scan is a single left-to-right pass (no backtracking), so cost is
// linear in the input. Callers bound the input's size first, since the limit
// differs by header.
package authparam

import (
	"errors"
	"strings"
)

// Errors reported by the scanners; their text is the SDK's parse error text.
var (
	ErrMalformed    = errors.New("mpp: malformed auth-param")
	ErrSeparator    = errors.New("mpp: malformed auth-param separator")
	ErrUnterminated = errors.New("mpp: unterminated quoted auth-param")
	ErrControl      = errors.New("mpp: invalid quoted-string value: control character")
	ErrTooMany      = errors.New("mpp: too many list elements")
)

func isAlnum(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9'
}

// IsTokenChar reports whether ch is a tchar (RFC 9110 §5.6.2).
func IsTokenChar(ch byte) bool {
	return isAlnum(ch) || strings.IndexByte("!#$%&'*+-.^_`|~", ch) >= 0
}

// IsOWS reports whether ch is SP or HTAB.
func IsOWS(ch byte) bool { return ch == ' ' || ch == '\t' }

// SkipOWS returns the index of the first byte at or after i that is not SP or
// HTAB.
func SkipOWS(s string, i int) int {
	for i < len(s) && IsOWS(s[i]) {
		i++
	}
	return i
}

// ScanToken returns the end of the token starting at i, or i when none starts
// there.
func ScanToken(s string, i int) int {
	for i < len(s) && IsTokenChar(s[i]) {
		i++
	}
	return i
}

// IsQuotedControl reports whether r is a control character a quoted-string
// cannot hold: every one but HTAB (RFC 9110 §5.6.4).
func IsQuotedControl(r rune) bool { return (r < 0x20 && r != '\t') || r == 0x7f }

// HasQuotedControl reports whether value holds a character IsQuotedControl
// refuses.
func HasQuotedControl(value string) bool { return strings.IndexFunc(value, IsQuotedControl) >= 0 }

// isLegacyUnicodeEscape reports whether s, the text after a backslash, starts
// with "u" and four hex digits: the \uXXXX escape older servers wrote.
func isLegacyUnicodeEscape(s string) bool {
	return len(s) >= 5 && s[0] == 'u' && strings.Trim(s[1:5], "0123456789abcdefABCDEF") == ""
}

// ScanQuoted reads the quoted-string whose opening quote is s[i] and returns
// its value, with each quoted-pair reduced to its octet (so "\u2014" reads
// "u2014"), and the index after the closing quote. legacy reports whether a
// quoted-pair was a backslash followed by "u" and four hex digits, the escape
// older SDK releases wrote for characters above U+00FF. A control character,
// escaped or not, other than HTAB is refused (RFC 9110 §5.6.4).
func ScanQuoted(s string, i int) (value string, next int, legacy bool, err error) {
	i++
	start := i
	var b *strings.Builder // set once a quoted-pair needs the value rewritten
	for ; i < len(s); i++ {
		switch ch := s[i]; {
		case ch == '"':
			if b == nil {
				return s[start:i], i + 1, legacy, nil
			}
			return b.String(), i + 1, legacy, nil
		case ch == '\\':
			if b == nil {
				b = new(strings.Builder)
				b.WriteString(s[start:i])
			}
			if i++; i >= len(s) {
				return "", 0, false, ErrUnterminated
			}
			legacy = legacy || isLegacyUnicodeEscape(s[i:])
			if IsQuotedControl(rune(s[i])) {
				return "", 0, false, ErrControl
			}
			b.WriteByte(s[i])
		case IsQuotedControl(rune(ch)):
			return "", 0, false, ErrControl
		case b != nil:
			b.WriteByte(ch)
		}
	}
	return "", 0, false, ErrUnterminated
}

// Unquoted calls fn with the index of every byte of s outside a
// quoted-string, in order, until fn returns false. The quotes and the bytes
// between them are not reported; a backslash inside a quoted-string quotes the
// next byte. It reports whether s ended inside a quoted-string.
func Unquoted(s string, fn func(i int) bool) (open bool) {
	escaped := false
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case escaped:
			escaped = false
		case open && ch == '\\':
			escaped = true
		case ch == '"':
			open = !open
		case !open && !fn(i):
			return false
		}
	}
	return open
}

// Split cuts s into the elements of a comma-separated list, ignoring commas
// inside quoted-strings; elements are trimmed and empty ones dropped (RFC 9110
// §5.6.1). boundary reports, for each top-level comma, where the next element
// starts, or a negative index to read on past that comma. A positive limit fails
// with ErrTooMany once there are more than limit elements; strict fails a list
// that ends inside a quoted-string with ErrUnterminated.
func Split(s string, boundary func(comma int) int, limit int, strict bool) ([]string, error) {
	var parts []string
	var err error
	start := 0
	add := func(end int) {
		part := strings.TrimSpace(s[start:end])
		switch {
		case part == "":
		case limit > 0 && len(parts) >= limit:
			err = ErrTooMany
		default:
			parts = append(parts, part)
		}
	}
	open := Unquoted(s, func(i int) bool {
		if s[i] != ',' {
			return true
		}
		if next := boundary(i); next >= 0 {
			add(i)
			start = next
		}
		return err == nil
	})
	if err == nil && open && strict {
		err = ErrUnterminated
	}
	if err == nil {
		add(len(s))
	}
	return parts, err
}

// SplitChallenges splits a possibly merged WWW-Authenticate or Authorization
// value into its challenges or credentials (RFC 9110 §11.6.1), keeping commas
// inside quoted-strings and between a scheme's own auth-params.
func SplitChallenges(header string) []string {
	header = strings.TrimSpace(header)
	parts, _ := Split(header, func(comma int) int { return nextChallengeStart(header, comma+1) }, 0, false)
	return parts
}

// nextChallengeStart returns the index of the auth-scheme starting a new
// challenge at or after start (past OWS), or -1 when what follows continues
// the current one.
func nextChallengeStart(header string, start int) int {
	start = SkipOWS(header, start)
	end := ScanToken(header, start)
	if end == start {
		return -1
	}
	// A bare scheme (no token68 or auth-params) ends at a comma or at the
	// end of the field; an auth-param always has an "=".
	if end >= len(header) || header[end] == ',' {
		return start
	}
	if !IsOWS(header[end]) {
		return -1
	}
	// OWS may come before an auth-param's "=" (RFC 9110 §11.2), so a token
	// then OWS then "=" is a parameter of the current scheme, not a new one.
	if next := SkipOWS(header, end); next < len(header) && header[next] == '=' {
		return -1
	}
	return start
}

// startsNextChallenge reports whether s[i:] starts another challenge of a
// WWW-Authenticate list rather than an auth-param: an auth-scheme token
// followed by OWS and then anything but "=" (auth-params, or a token68, whose
// characters are tchars and "/"). A token
// followed directly by another character, by OWS and a character that can start
// neither an auth-param nor a token68 (such as ":"), or ending the list, is
// left to Each, which rejects it, so malformed syntax never truncates a
// challenge.
func startsNextChallenge(s string, i int) bool {
	end := ScanToken(s, i)
	next := SkipOWS(s, end)
	return end > i && next > end && next < len(s) && s[next] != '=' && (IsTokenChar(s[next]) || s[next] == '/')
}

// FindScheme returns the index just past the first occurrence of scheme in
// header (case-insensitive) and the OWS after it, or -1. The scheme starts the
// value or follows a comma outside quoted-strings, so it may follow other
// challenges in the same value.
func FindScheme(header, scheme string) int {
	found := -1
	Unquoted(header, func(i int) bool {
		end := i + len(scheme)
		if end >= len(header) || !strings.EqualFold(header[i:end], scheme) || !IsOWS(header[end]) {
			return true
		}
		boundary := i - 1
		for boundary >= 0 && IsOWS(header[boundary]) {
			boundary--
		}
		if boundary >= 0 && header[boundary] != ',' {
			return true
		}
		found = SkipOWS(header, end)
		return false
	})
	return found
}

// SchemeSeparatorOK checks the whitespace between an auth-scheme and its
// auth-params. start is the index FindScheme returned, just past that OWS.
// challenge = auth-scheme [ 1*SP ( token68 / #auth-param ) ] (RFC 9110 §11.3),
// so a tab may not separate them; a tab after the spaces is OWS only before the
// comma of an empty list element.
func SchemeSeparatorOK(header string, start int) bool {
	end := start
	for end > 0 && IsOWS(header[end-1]) {
		end--
	}
	rest := header[end:]
	afterSpaces := strings.TrimLeft(rest, " ")
	return rest[0] == ' ' && (!strings.HasPrefix(afterSpaces, "\t") || strings.HasPrefix(strings.TrimLeft(afterSpaces, " \t"), ","))
}

// Param is one auth-param: name "=" ( token / quoted-string ) (RFC 9110 §11.2).
type Param struct {
	Name   string // as written; names are case-insensitive
	Value  string // the token, or the quoted-string with its quoted-pairs reduced
	Quoted bool   // the value was a quoted-string
	Legacy bool   // a quoted value held a legacy \uXXXX escape
}

// Each scans the auth-param list s and calls fn with each auth-param in order,
// so fn's error, if any, comes before a later syntax error. It ends without
// error at the end of s or at an auth-scheme that starts the next challenge of
// the list. An auth-param must be followed by OWS and a comma or the end of s;
// tolerate, when non-nil, lets a quoted param followed by anything else end the
// scan instead of failing (the rest of s is ignored).
func Each(s string, tolerate func(Param) bool, fn func(Param) error) error {
	for i := 0; i < len(s); {
		if s[i] == ',' || IsOWS(s[i]) {
			i++
			continue
		}
		if startsNextChallenge(s, i) {
			return nil
		}

		// Auth-param names are tokens (RFC 9110 §5.6.2).
		end := ScanToken(s, i)
		if end == i {
			return ErrMalformed
		}
		p := Param{Name: s[i:end]}
		if i = SkipOWS(s, end); i >= len(s) || s[i] != '=' {
			return ErrMalformed
		}
		i = SkipOWS(s, i+1)

		if p.Quoted = i < len(s) && s[i] == '"'; p.Quoted {
			var err error
			if p.Value, i, p.Legacy, err = ScanQuoted(s, i); err != nil {
				return err
			}
		} else {
			// An unquoted value is a token (1*tchar).
			if end = ScanToken(s, i); end == i {
				return ErrMalformed
			}
			p.Value, i = s[i:end], end
		}
		if err := fn(p); err != nil {
			return err
		}

		if i = SkipOWS(s, i); i < len(s) && s[i] != ',' {
			if p.Quoted && tolerate != nil && tolerate(p) {
				return nil
			}
			return ErrSeparator
		}
	}
	return nil
}
