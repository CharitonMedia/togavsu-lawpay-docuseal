// Package adapters is the module's DocuSeal client and the cents parser its forms use.
package adapters

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// ErrCents is an amount that is not a non-negative whole number of cents.
var ErrCents = errors.New("adapters: an amount is a non-negative whole number of cents")

// ParseCents reads an integer number of cents. A fraction, a sign, an exponent or anything
// else that isn't digits is refused, so no amount is ever converted through dollars.
func ParseCents(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, ErrCents
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, ErrCents
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, ErrCents
	}
	return v, nil
}

// ParseCentsJSON reads a cents value that arrives as a JSON number or a JSON string. An
// absent value is zero.
func ParseCentsJSON(raw json.RawMessage) (int64, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return ParseCents(s)
	}
	return ParseCents(string(raw))
}
