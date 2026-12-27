package gamedetect

import "testing"

func TestFormatScoreShort(t *testing.T) {
	for score, want := range map[int]string{950904: "950k", 999940: "999k", 999999: "999k", 1000000: "PG"} {
		if got := FormatScoreShort(score); got != want {
			t.Errorf("FormatScoreShort(%d) = %q, want %q", score, got, want)
		}
	}
}

func TestGradeForScore(t *testing.T) {
	for score, want := range map[int]string{
		0: "", 333792: "F", 499999: "F", 500000: "D", 899999: "A", 946612: "AA+", 950486: "AAA", 991026: "SSS", 1000000: "SSS+",
	} {
		if got := GradeForScore(score); got != want {
			t.Errorf("GradeForScore(%d) = %q, want %q", score, got, want)
		}
	}
}

func TestParsePlate(t *testing.T) {
	for raw, want := range map[string]string{
		"ROUGH": "ROUGH", "R0UGH": "ROUGH", " Extreme\n": "EXTREME", "TALENTEO": "TALENTED", "": "", "GAME": "", "XXXX": "",
	} {
		if got := parsePlate(raw); got != want {
			t.Errorf("parsePlate(%q) = %q, want %q", raw, got, want)
		}
	}
}
