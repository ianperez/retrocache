package storage

import (
	"slices"
	"strings"
)

// NormalizeAgeRating normalizes a (board, value) pair from LaunchBox, ScreenScraper, or IGDB
// into a canonical uppercase "<BOARD>:<CODE>" identifier (e.g. "ESRB:E10+", "PEGI:12", "CERO:B").
// Returns ("", false) for unrated/unknown/unsupported values.
func NormalizeAgeRating(board, rawValue string) (string, bool) {
	b := canonicalAgeBoard(board)
	if b == "" {
		return "", false
	}
	v := strings.TrimSpace(rawValue)
	if v == "" {
		return "", false
	}
	code := canonicalAgeValue(b, v)
	if code == "" {
		return "", false
	}
	return b + ":" + code, true
}

// NormalizeAgeRatingCode parses and normalizes a combined "<BOARD>:<VALUE>" string
// (e.g. "esrb:T - Teen" -> "ESRB:T").
func NormalizeAgeRatingCode(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	board, val, ok := strings.Cut(s, ":")
	if !ok {
		return "", false
	}
	return NormalizeAgeRating(board, val)
}

// NormalizeAgeRatings normalizes, deduplicates, and deterministically sorts a slice of
// combined "<BOARD>:<VALUE>" age rating codes. Always returns a non-nil slice ([]string{} when empty).
func NormalizeAgeRatings(codes []string) []string {
	if len(codes) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(codes))
	out := make([]string, 0, len(codes))
	for _, raw := range codes {
		norm, ok := NormalizeAgeRatingCode(raw)
		if !ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out
}

func canonicalAgeBoard(raw string) string {
	key := strings.ToUpper(strings.TrimSpace(raw))
	key = strings.ReplaceAll(key, "-", "_")
	key = strings.ReplaceAll(key, " ", "_")
	switch key {
	case "ESRB":
		return "ESRB"
	case "PEGI":
		return "PEGI"
	case "CERO":
		return "CERO"
	case "USK":
		return "USK"
	case "GRAC", "GRB":
		return "GRAC"
	case "CLASS_IND", "CLASSIND", "DJCTQ":
		return "CLASS_IND"
	case "ACB", "OFLC":
		return "ACB"
	default:
		return ""
	}
}

func canonicalAgeValue(board, raw string) string {
	norm := strings.ToUpper(strings.TrimSpace(raw))
	if norm == "" {
		return ""
	}
	// Strip optional leading board prefix (e.g., "PEGI 12", "CERO_B", "USK 16", "CLASS_IND_L", "ACB_MA15").
	for _, prefix := range []string{board + ":", board + "_", board + " ", board + "-"} {
		if strings.HasPrefix(norm, prefix) {
			norm = strings.TrimSpace(norm[len(prefix):])
			break
		}
	}
	// Strip LaunchBox-style " - Description" suffix (e.g., "E10+ - Everyone 10+" -> "E10+").
	if head, _, hasDash := strings.Cut(norm, " - "); hasDash {
		norm = strings.TrimSpace(head)
	}
	// Collapse spaces/underscores for canonical matching.
	compact := strings.NewReplacer("_", "", " ", "", "-", "").Replace(norm)

	switch board {
	case "ESRB":
		switch compact {
		case "NOTRATED", "UNRATED", "NR", "NONE", "PENDING":
			return ""
		case "RP", "RATINGPENDING":
			return "RP"
		case "EC", "EARLYCHILDHOOD":
			return "EC"
		case "E", "EVERYONE", "KA", "KIDSTOADULTS", "6":
			return "E"
		case "E10+", "E10", "EVERYONE10+", "EVERYONE10", "10", "10+":
			return "E10+"
		case "T", "TEEN", "13", "13+":
			return "T"
		case "M", "MATURE", "MATURE17+", "M17+", "17", "17+":
			return "M"
		case "AO", "ADULTSONLY", "ADULTSONLY18+", "AO18+", "18", "18+":
			return "AO"
		}
	case "PEGI":
		switch compact {
		case "3", "3+", "THREE":
			return "3"
		case "7", "7+", "SEVEN":
			return "7"
		case "12", "12+", "TWELVE":
			return "12"
		case "16", "16+", "SIXTEEN":
			return "16"
		case "18", "18+", "EIGHTEEN":
			return "18"
		}
	case "CERO":
		switch compact {
		case "A", "ALL", "ALLAGES":
			return "A"
		case "B", "12", "12+":
			return "B"
		case "C", "15", "15+":
			return "C"
		case "D", "17", "17+":
			return "D"
		case "Z", "18", "18+":
			return "Z"
		}
	case "USK":
		switch compact {
		case "0", "ALL", "AB0":
			return "0"
		case "6", "6+", "AB6":
			return "6"
		case "12", "12+", "AB12":
			return "12"
		case "16", "16+", "AB16":
			return "16"
		case "18", "18+", "AB18":
			return "18"
		}
	case "GRAC":
		switch compact {
		case "ALL":
			return "ALL"
		case "12", "12+", "TWELVE":
			return "12"
		case "15", "15+", "FIFTEEN":
			return "15"
		case "18", "18+", "EIGHTEEN":
			return "18"
		case "19", "19+", "NINETEEN":
			return "19"
		case "TESTING":
			return "TESTING"
		}
	case "CLASS_IND":
		switch compact {
		case "L", "LIVRE":
			return "L"
		case "10", "10+", "TEN":
			return "10"
		case "12", "12+", "TWELVE":
			return "12"
		case "14", "14+", "FOURTEEN":
			return "14"
		case "16", "16+", "SIXTEEN":
			return "16"
		case "18", "18+", "EIGHTEEN":
			return "18"
		}
	case "ACB":
		switch compact {
		case "G", "GENERAL":
			return "G"
		case "PG", "PARENTALGUIDANCE":
			return "PG"
		case "M", "MATURE":
			return "M"
		case "MA15", "MA15+":
			return "MA15+"
		case "R18", "R18+":
			return "R18+"
		case "RC", "REFUSEDCLASSIFICATION":
			return "RC"
		}
	}
	return ""
}
