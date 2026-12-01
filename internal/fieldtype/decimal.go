package fieldtype

import (
	"math/big"
	"strings"
)

// canonicalDecimal validates a plain decimal string (no exponent, no
// whitespace) and returns its canonical form: no leading zeros, no trailing
// fractional zeros, no minus sign on zero.
func canonicalDecimal(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	body := raw
	negative := false
	if body[0] == '-' {
		negative = true
		body = body[1:]
	} else if body[0] == '+' {
		return "", false
	}
	if body == "" {
		return "", false
	}
	intPart := body
	fracPart := ""
	hasDot := false
	if index := strings.IndexByte(body, '.'); index >= 0 {
		hasDot = true
		intPart = body[:index]
		fracPart = body[index+1:]
	}
	if intPart == "" {
		return "", false
	}
	if hasDot && fracPart == "" {
		return "", false
	}
	if !allDigits(intPart) || !allDigits(fracPart) {
		return "", false
	}
	intPart = strings.TrimLeft(intPart, "0")
	if intPart == "" {
		intPart = "0"
	}
	fracPart = strings.TrimRight(fracPart, "0")
	out := intPart
	if fracPart != "" {
		out += "." + fracPart
	}
	if negative && out != "0" {
		out = "-" + out
	}
	return out, true
}

func allDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// decimalDigits counts the digits of a canonical decimal, sign and point
// excluded. It bounds what a numeric cast and a decimal comparison have to
// carry, so a scale of forty thousand zeros counts as the digits it is.
func decimalDigits(canonical string) int {
	digits := 0
	for _, r := range canonical {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	return digits
}

// decimalPlaces returns the number of fractional digits of a canonical
// decimal.
func decimalPlaces(canonical string) int {
	index := strings.IndexByte(canonical, '.')
	if index < 0 {
		return 0
	}
	return len(canonical) - index - 1
}

// compareDecimals returns -1, 0 or 1 for a < b, a == b, a > b.
func compareDecimals(a, b string) int {
	left, okLeft := new(big.Rat).SetString(a)
	right, okRight := new(big.Rat).SetString(b)
	if !okLeft || !okRight {
		return strings.Compare(a, b)
	}
	return left.Cmp(right)
}

// CanonicalDecimal is the exported form used by tickets 07 and 08 for unique
// value normalization and range comparison.
func CanonicalDecimal(raw string) (string, bool) { return canonicalDecimal(raw) }

// CompareDecimals is the exported form used by ticket 08.
func CompareDecimals(a, b string) int { return compareDecimals(a, b) }
