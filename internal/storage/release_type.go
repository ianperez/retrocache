package storage

import (
	"regexp"
	"strings"
)

// Canonical release_type values stored in games.release_type ("" = unknown / unclassified).
const (
	ReleaseTypeOfficial   = "official"
	ReleaseTypeROMHack    = "rom_hack"
	ReleaseTypeHomebrew   = "homebrew"
	ReleaseTypeUnlicensed = "unlicensed"
	ReleaseTypePrototype  = "prototype"
	ReleaseTypeDemo       = "demo"
	ReleaseTypeBIOS       = "bios"
)

// unofficialReleaseTypes lists all canonical release_type values excluded by hide_unofficial=true.
var (
	unofficialReleaseTypes = []string{
		ReleaseTypeROMHack,
		ReleaseTypeHomebrew,
		ReleaseTypeUnlicensed,
		ReleaseTypePrototype,
		ReleaseTypeDemo,
		ReleaseTypeBIOS,
	}

	unofficialReleaseTypesSQL = "'" + strings.Join(unofficialReleaseTypes, "', '") + "'"
)

// IsUnofficialReleaseType reports whether rt is one of the canonical unofficial release types.
func IsUnofficialReleaseType(rt string) bool {
	switch strings.ToLower(strings.TrimSpace(rt)) {
	case ReleaseTypeROMHack,
		ReleaseTypeHomebrew,
		ReleaseTypeUnlicensed,
		ReleaseTypePrototype,
		ReleaseTypeDemo,
		ReleaseTypeBIOS:
		return true
	default:
		return false
	}
}

// isPreReleaseType reports whether rt is a pre-release/promo variant of a retail title
// (prototype or demo) that may legitimately share a canonical record with its retail release.
func isPreReleaseType(rt string) bool {
	switch strings.ToLower(strings.TrimSpace(rt)) {
	case ReleaseTypePrototype, ReleaseTypeDemo:
		return true
	default:
		return false
	}
}

// isDistinctUnofficialType reports whether rt represents a distinct non-official work
// (rom_hack, homebrew, unlicensed, bios) that must never be folded into an official title.
func isDistinctUnofficialType(rt string) bool {
	switch strings.ToLower(strings.TrimSpace(rt)) {
	case ReleaseTypeROMHack, ReleaseTypeHomebrew, ReleaseTypeUnlicensed, ReleaseTypeBIOS:
		return true
	default:
		return false
	}
}

// isHomebrewOrUnlicensed reports whether rt is homebrew or unlicensed — the two distinct
// unofficial classes that legitimately overlap between No-Intro "(Aftermarket) (Unl)"
// and LaunchBox "<ReleaseType>Unlicensed</ReleaseType>".
func isHomebrewOrUnlicensed(rt string) bool {
	switch strings.ToLower(strings.TrimSpace(rt)) {
	case ReleaseTypeHomebrew, ReleaseTypeUnlicensed:
		return true
	default:
		return false
	}
}

// NormalizeReleaseType maps canonical release_type strings and LaunchBox <ReleaseType> values
// onto RetroCache's canonical enum. Returns ("", true) for empty input and ("", false) for unknown
// non-empty values.
func NormalizeReleaseType(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true
	}
	norm := strings.ToLower(s)
	norm = strings.ReplaceAll(norm, "-", "_")
	norm = strings.ReplaceAll(norm, " ", "_")
	for strings.Contains(norm, "__") {
		norm = strings.ReplaceAll(norm, "__", "_")
	}

	switch norm {
	case "official", "released", "retail", "commercial":
		return ReleaseTypeOfficial, true
	case "rom_hack", "romhack", "hack", "mod":
		return ReleaseTypeROMHack, true
	case "homebrew", "aftermarket":
		return ReleaseTypeHomebrew, true
	case "unlicensed", "unl", "pirate", "bootleg":
		return ReleaseTypeUnlicensed, true
	case "prototype", "proto", "unreleased", "beta", "alpha", "cancelled", "canceled":
		return ReleaseTypePrototype, true
	case "demo", "sample", "kiosk", "promo", "promotional":
		return ReleaseTypeDemo, true
	case "bios", "test_program":
		return ReleaseTypeBIOS, true
	default:
		return "", false
	}
}

var bracketedTagRe = regexp.MustCompile(`[\(\[]([^\)\]]+)[\)\]]`)

// InferReleaseTypeFromTitle inspects parenthetical and bracketed DAT/MAME tags in title
// (splitting comma-separated compound tags like "(US, prototype)" or "(World, bootleg)")
// and returns the highest-priority unofficial release type, or "" for untagged retail titles.
func InferReleaseTypeFromTitle(title string) string {
	matches := bracketedTagRe.FindAllStringSubmatch(title, -1)
	if len(matches) == 0 {
		return ""
	}
	best := ""
	bestPrio := 0
	for _, m := range matches {
		for _, part := range strings.Split(m[1], ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok == "" {
				continue
			}
			rt, prio := classifyDATTagToken(tok)
			if rt != "" && prio > bestPrio {
				best = rt
				bestPrio = prio
			}
		}
	}
	return best
}

// classifyDATTagToken maps a single normalized DAT tag token to (canonicalReleaseType, priority)
// using strictly distinct priority tiers so compound tag order never alters classification:
// bios (7) > rom_hack (6) > pirate/bootleg -> unlicensed (5) > homebrew/aftermarket (4) >
// unl/unlicensed (3) > prototype (2) > demo (1).
func classifyDATTagToken(tok string) (string, int) {
	switch {
	case tok == "bios" || tok == "test program":
		return ReleaseTypeBIOS, 7
	case tok == "hack" || strings.HasPrefix(tok, "hack ") || strings.HasSuffix(tok, " hack") || tok == "rom hack" || tok == "romhack":
		return ReleaseTypeROMHack, 6
	case tok == "pirate" || strings.HasPrefix(tok, "pirate ") || tok == "bootleg" || strings.HasPrefix(tok, "bootleg "):
		return ReleaseTypeUnlicensed, 5
	case tok == "homebrew" || tok == "aftermarket":
		return ReleaseTypeHomebrew, 4
	case tok == "unl" || tok == "unlicensed":
		return ReleaseTypeUnlicensed, 3
	case tok == "proto" || strings.HasPrefix(tok, "proto ") || tok == "prototype" || strings.HasPrefix(tok, "prototype ") ||
		tok == "beta" || strings.HasPrefix(tok, "beta ") || tok == "alpha" || strings.HasPrefix(tok, "alpha ") || tok == "unreleased":
		return ReleaseTypePrototype, 2
	case tok == "demo" || strings.HasPrefix(tok, "demo ") || strings.HasSuffix(tok, " demo") ||
		tok == "kiosk" || strings.HasPrefix(tok, "kiosk ") ||
		tok == "sample" || strings.HasPrefix(tok, "sample ") ||
		tok == "promo" || strings.HasPrefix(tok, "promo ") || tok == "promotional":
		return ReleaseTypeDemo, 1
	default:
		return "", 0
	}
}
