package podcairn

import (
	"errors"
	"math/big"
	"strconv"
	"strings"
)

// Size settings are stored, configured and validated in an exact integer
// base unit (bytes, KiB or MiB). The browser presentation and input accept
// explicit binary (KiB, MiB, GiB, TiB) and decimal (kB, MB, GB, TB) units and
// convert them exactly to that base unit before the canonical parser checks
// the value. Nothing is rounded: a quantity that is not a whole number of base
// units is refused.
type sizeBase int64

const (
	sizeBytes sizeBase = 1
	sizeKiB   sizeBase = 1 << 10
	sizeMiB   sizeBase = 1 << 20
)

var sizeSettingBase = map[string]sizeBase{
	"VERIFY_BYTES":                  sizeBytes,
	"DISK_RESERVE_BYTES":            sizeBytes,
	"OPML_MAX_BYTES":                sizeBytes,
	"FEED_MAX_BYTES":                sizeBytes,
	"ACQUISITION_MAX_EPISODE_MIB":   sizeMiB,
	"ACQUISITION_MAX_ARTWORK_KIB":   sizeKiB,
	"ACQUISITION_MAX_COMPANION_MIB": sizeMiB,
	"ACQUISITION_PASS_MIB":          sizeMiB,
}

var errSizeInput = errors.New("size must be a whole number of bytes with an explicit unit such as 512 MiB, 1.5 GiB or 2 GB")

var binaryUnits = []struct {
	name  string
	bytes int64
}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}}

// sizeUnit resolves a case-insensitive unit. Single-letter and "KB"-style
// prefixes are accepted only in the documented decimal (SI) meaning; bare
// K, M, G and T are ambiguous and refused.
func sizeUnit(u string) (int64, bool) {
	switch strings.ToLower(u) {
	case "b", "byte", "bytes":
		return 1, true
	case "kib":
		return 1 << 10, true
	case "mib":
		return 1 << 20, true
	case "gib":
		return 1 << 30, true
	case "tib":
		return 1 << 40, true
	case "kb":
		return 1e3, true
	case "mb":
		return 1e6, true
	case "gb":
		return 1e9, true
	case "tb":
		return 1e12, true
	}
	return 0, false
}

// parseSizeSetting returns the canonical decimal string in the setting's base
// unit. A bare integer keeps its existing meaning in that base unit, so exact
// values entered before this presentation existed still round-trip.
func parseSizeSetting(input string, base sizeBase) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" || len(s) > 64 {
		return "", errSizeInput
	}
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	number, unit := s[:i], strings.TrimSpace(s[i:])
	if unit == "" {
		if strings.Contains(number, ".") {
			return "", errSizeInput
		}
		// The canonical preference parser validates the exact integer.
		return number, nil
	}
	whole, frac, dotted := strings.Cut(number, ".")
	if whole == "" || dotted && frac == "" || strings.Contains(frac, ".") || len(frac) > 12 {
		return "", errSizeInput
	}
	factor, ok := sizeUnit(unit)
	if !ok {
		return "", errSizeInput
	}
	// value = digits / 10^len(frac) * factor / base, which must be integral.
	n, ok := new(big.Int).SetString(whole+frac, 10)
	if !ok {
		return "", errSizeInput
	}
	n.Mul(n, big.NewInt(factor))
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(frac))), nil)
	den.Mul(den, big.NewInt(int64(base)))
	q, r := new(big.Int).QuoRem(n, den, new(big.Int))
	if r.Sign() != 0 {
		return "", errSizeInput
	}
	if !q.IsInt64() {
		return "", errors.New("size exceeds the supported range")
	}
	return q.String(), nil
}

// sizeText presents an exact base-unit value with the largest binary unit
// whose exact decimal needs at most three fractional digits.
func sizeText(value string, base sizeBase) (string, bool) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return value, false
	}
	b := new(big.Int).Mul(big.NewInt(n), big.NewInt(int64(base)))
	for _, u := range binaryUnits {
		if b.Cmp(big.NewInt(u.bytes)) < 0 {
			continue
		}
		if text, ok := exactDecimal(b, u.bytes, 3); ok {
			return text + " " + u.name, true
		}
	}
	return groupDigits(b.String()) + " bytes", true
}

func exactDecimal(n *big.Int, unit int64, digits int) (string, bool) {
	r := new(big.Rat).SetFrac(n, big.NewInt(unit))
	text := r.FloatString(digits)
	if back, ok := new(big.Rat).SetString(text); !ok || back.Cmp(r) != 0 {
		return "", false
	}
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text, true
}

// sizeDetail presents a value with the largest fitting binary unit and the
// exact byte count, marking a rounded unit figure as approximate, so an
// unusual stored value is never hidden by presentation.
func sizeDetail(value string, base sizeBase) string {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return value
	}
	b := new(big.Int).Mul(big.NewInt(n), big.NewInt(int64(base)))
	exact := groupDigits(b.String()) + " bytes"
	for _, u := range binaryUnits {
		if b.Cmp(big.NewInt(u.bytes)) < 0 {
			continue
		}
		if text, ok := exactDecimal(b, u.bytes, 3); ok {
			return text + " " + u.name + " (" + exact + ")"
		}
		return "≈ " + new(big.Rat).SetFrac(b, big.NewInt(u.bytes)).FloatString(2) + " " + u.name + " (" + exact + ")"
	}
	return exact
}

func groupDigits(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}
