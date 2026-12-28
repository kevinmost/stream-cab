package gamedetect

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// FormatScoreShort renders a positive score for titles: thousands rounded down
// ("950k"), or "PG" for a perfect game.
func FormatScoreShort(score int) string {
	if score >= 1_000_000 {
		return "PG"
	}
	return fmt.Sprintf("%dk", score/1000)
}

// scoreGrades maps the lowest score for each letter grade, best first.
var scoreGrades = []struct {
	min   int
	grade string
}{
	{995_000, "SSS+"}, {990_000, "SSS"}, {985_000, "SS+"}, {980_000, "SS"},
	{975_000, "S+"}, {970_000, "S"}, {960_000, "AAA+"}, {950_000, "AAA"},
	{940_000, "AA+"}, {920_000, "AA"}, {900_000, "A+"}, {800_000, "A"},
	{700_000, "B"}, {600_000, "C"}, {500_000, "D"},
}

// GradeForScore returns the letter grade for a positive score, or "" if there is no score.
// Keep it in sync with gradeForScore in web/src/lib/hub.ts.
func GradeForScore(score int) string {
	if score <= 0 {
		return ""
	}
	for _, g := range scoreGrades {
		if score >= g.min {
			return g.grade
		}
	}
	return "F"
}

// plateNames are the plates a passing player can get, from worst to best.
var plateNames = []string{"ROUGH", "FAIR", "TALENTED", "MARVELOUS", "SUPERB", "EXTREME", "ULTIMATE", "PERFECT"}

// parsePlate returns the plate that OCR text names, allowing for a few misread letters, or "".
func parsePlate(raw string) string {
	word := strings.Map(func(r rune) rune {
		if r = unicode.ToUpper(r); r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, raw)
	for _, name := range plateNames {
		if levenshtein(word, name) <= len(name)/3 {
			return name
		}
	}
	return ""
}

// IsPlate reports whether name is a known plate.
func IsPlate(name string) bool { return slices.Contains(plateNames, name) }

// FormatResultShort renders a score with its grade and plate for titles, such as
// "946k AA+ RG". A perfect game is just "PG", which already implies both.
func FormatResultShort(score int, plate string) string {
	if score >= 1_000_000 {
		return FormatScoreShort(score)
	}
	var parts []string
	if score > 0 {
		parts = append(parts, FormatScoreShort(score), GradeForScore(score))
	}
	if IsPlate(plate) {
		// Every plate is abbreviated as its first letter and G for GAME.
		parts = append(parts, plate[:1]+"G")
	}
	return strings.Join(parts, " ")
}
