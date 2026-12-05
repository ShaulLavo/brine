package registryauth

import (
	"net/http"
	"strings"
)

// This WWW-Authenticate parser is ported from containers/image v5.34.3
// docker/wwwauthenticate.go (Apache-2.0, licence text in
// third_party/containers-image/LICENSE), itself based on docker/distribution.
// Brine must read a registry's challenge exactly as the runner's Podman does,
// so it validates the realm Podman will send credentials to. Matching
// Podman's parser matters more here than full RFC 7235 coverage: like Podman,
// it reads one challenge per header line, lowercases the scheme and parameter
// names, skips whitespace after the scheme and between parameters, accepts any
// parameter order and extra parameters, and unescapes quoted strings.

// Challenge is one WWW-Authenticate challenge.
type Challenge struct {
	Scheme     string
	Parameters map[string]string
}

type octetType byte

const (
	isToken octetType = 1 << iota
	isSpace
)

var octetTypes = func() (types [256]octetType) {
	for c := range 256 {
		var t octetType
		isCtl := c <= 31 || c == 127
		isChar := c <= 127
		isSeparator := strings.ContainsRune(" \t\"(),/:;<=>?@[]\\{}", rune(c))
		if strings.ContainsRune(" \t\r\n", rune(c)) {
			t |= isSpace
		}
		if isChar && !isCtl && !isSeparator {
			t |= isToken
		}
		types[c] = t
	}
	return types
}()

func ParseChallenges(header http.Header) []Challenge {
	challenges := []Challenge{}
	for _, h := range header.Values("WWW-Authenticate") {
		scheme, params := parseValueAndParams(h)
		if scheme != "" {
			challenges = append(challenges, Challenge{Scheme: scheme, Parameters: params})
		}
	}
	return challenges
}

func parseValueAndParams(header string) (string, map[string]string) {
	params := make(map[string]string)
	value, s := expectToken(header)
	if value == "" {
		return "", params
	}
	value = strings.ToLower(value)
	s = "," + skipSpace(s)
	for strings.HasPrefix(s, ",") {
		var key, param string
		key, s = expectToken(skipSpace(s[1:]))
		if key == "" || !strings.HasPrefix(s, "=") {
			return value, params
		}
		param, s = expectTokenOrQuoted(s[1:])
		if param == "" {
			return value, params
		}
		params[strings.ToLower(key)] = param
		s = skipSpace(s)
	}
	return value, params
}

func skipSpace(s string) string {
	i := 0
	for i < len(s) && octetTypes[s[i]]&isSpace != 0 {
		i++
	}
	return s[i:]
}

func expectToken(s string) (string, string) {
	i := 0
	for i < len(s) && octetTypes[s[i]]&isToken != 0 {
		i++
	}
	return s[:i], s[i:]
}

func expectTokenOrQuoted(s string) (string, string) {
	if !strings.HasPrefix(s, `"`) {
		return expectToken(s)
	}
	s = s[1:]
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return s[:i], s[i+1:]
		case '\\':
			return unescapeQuoted(s, i)
		}
	}
	return "", ""
}

// unescapeQuoted finishes a quoted string whose first backslash is at i.
func unescapeQuoted(s string, i int) (string, string) {
	p := make([]byte, 0, len(s))
	p = append(p, s[:i]...)
	escape := true
	for i++; i < len(s); i++ {
		b := s[i]
		switch {
		case escape:
			escape = false
			p = append(p, b)
		case b == '\\':
			escape = true
		case b == '"':
			return string(p), s[i+1:]
		default:
			p = append(p, b)
		}
	}
	return "", ""
}
