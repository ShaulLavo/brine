package drop

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const Alphabet = "23456789abcdefghjkmnpqrstuvwxyz"
const candidatesPerLength = 16
const maxNameLength = 12
const entropyDrawsPerSymbol = 128

var (
	ErrName             = errors.New("invalid drop name")
	ErrNameUsed         = errors.New("drop name already used")
	ErrNamesExhausted   = errors.New("drop name allocation exhausted")
	ErrEntropyExhausted = errors.New("drop entropy rejection budget exhausted")
)

var labelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type Name string

func validName(raw string) bool {
	return labelPattern.MatchString(raw) && !strings.HasPrefix(raw, "xn--")
}

// Custom checks canonical spelling and all historical occupancy. The caller
// must atomically reserve the result; this pure check does not allocate a row.
func (n Namespace) Custom(raw string, used func(Name) bool) (Name, error) {
	if n.zone == "" || !validName(raw) || n.reserved(raw) || len(raw)+1+len(n.zone) > 253 {
		return "", ErrName
	}
	if used(Name(raw)) {
		return "", ErrNameUsed
	}
	return Name(raw), nil
}

// Allocate uses only injected entropy. used must include live names and permanent
// tombstones; concurrent reservation and capacity remain the caller's job.
func (n Namespace) Allocate(random io.Reader, used func(Name) bool) (Name, error) {
	if n.zone == "" {
		return "", ErrName
	}
	for length := 4; length <= maxNameLength; length++ {
		if len(n.zone)+1+length > 253 {
			return "", ErrNamesExhausted
		}
		candidate, err := n.tryLength(random, used, length)
		if err != nil {
			return "", err
		}
		if candidate != "" {
			return candidate, nil
		}
	}
	return "", ErrNamesExhausted
}

func (n Namespace) tryLength(random io.Reader, used func(Name) bool, length int) (Name, error) {
	for range candidatesPerLength {
		candidate, err := randomLabel(random, length)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(candidate, "xn") || n.reserved(candidate) || used(Name(candidate)) {
			continue
		}
		return Name(candidate), nil
	}
	return "", nil
}

func randomLabel(random io.Reader, length int) (string, error) {
	result := make([]byte, length)
	for i := range result {
		ch, err := randomSymbol(random)
		if err != nil {
			return "", err
		}
		result[i] = ch
	}
	return string(result), nil
}

func randomSymbol(random io.Reader) (byte, error) {
	var b [1]byte
	for range entropyDrawsPerSymbol {
		if _, err := io.ReadFull(random, b[:]); err != nil {
			return 0, fmt.Errorf("drop entropy: %w", err)
		}
		// 248 is divisible by 31. Reject the tail instead of introducing modulo bias.
		if int(b[0]) < 256-256%len(Alphabet) {
			return Alphabet[int(b[0])%len(Alphabet)], nil
		}
	}
	return 0, ErrEntropyExhausted
}
