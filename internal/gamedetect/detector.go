// Package gamedetect provides a pluggable framework for detecting active players
// (and future game metadata) directly from raw OBS capture source frames.
package gamedetect

import (
	"context"
	"errors"
	"image"
	"regexp"
	"sort"
	"strings"
	"time"
)

// GamePIUPhoenix2 is the canonical game profile ID for Pump It Up Phoenix 2.
const GamePIUPhoenix2 = "piu_phoenix_2"

// ErrOCRUnavailable is returned when no local OCR backend is available on the host OS.
var ErrOCRUnavailable = errors.New("local OCR engine is not available on this platform")

// GameProfile describes a selectable game detection profile exposed to arcade admins.
type GameProfile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RegionSpec defines a normalized [0,1] rectangular crop box inside a capture source frame.
type RegionSpec struct {
	Key   string
	Label string
	X     float64
	Y     float64
	W     float64
	H     float64
}

// OCREngine extracts text from a batch of cropped images keyed by region identifier.
type OCREngine interface {
	RecognizeBatch(ctx context.Context, images map[string]image.Image) (map[string]string, error)
}

// DebugRegion holds diagnostic information for one HUD region during Test Detection.
// X, Y, W and H are fractions of the captured frame.
type DebugRegion struct {
	Key     string  `json:"key"`
	Label   string  `json:"label"`
	OCRText string  `json:"ocr_text"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	W       float64 `json:"w"`
	H       float64 `json:"h"`
}

// DetectedSongPlayer holds one non-rival player's chart and score detected on a Stage Result screen.
type DetectedSongPlayer struct {
	RawTag string `json:"raw_tag,omitempty"`
	Side   int    `json:"side,omitempty"`
	Chart  string `json:"chart,omitempty"`
	Score  int    `json:"score,omitempty"`
	// HasPlate reports whether a plate is showing. Only players who passed get one, but it
	// appears shortly after the score. Plate is its name, or "" if unreadable.
	HasPlate bool   `json:"has_plate,omitempty"`
	Plate    string `json:"plate,omitempty"`
	// NoPlateFor is how long the final score has been showing without a plate.
	NoPlateFor time.Duration `json:"-"`
	// Upscore is set if the screen says how much the score beat the player's old best by.
	Upscore bool `json:"upscore,omitempty"`
	// PumbilityUp is set if the player's Pumbility went up while the results were showing. It
	// takes more than one frame to tell.
	PumbilityUp bool `json:"-"`
}

// ResultSide is what one side of a Stage Result frame shows, as far as it can be told
// without OCR.
type ResultSide struct {
	// Score is 0 until the final score is showing.
	Score    int
	HasPlate bool
	// ScoreGain is how much the score beat the old best by, or 0 if the screen does not say so.
	ScoreGain int
	// Pumbility is the player's rating in hundredths, or -1 if it could not be read.
	Pumbility int
}

// PlateReading is how well one side's plate could be read, for the diagnostic log.
type PlateReading struct {
	// State is a value of the log's "plate" field: "read", "misread", "blank" or "not_seen".
	State string
	// Match is how much the frame looks like it has a plate there, from 0 to 1.
	Match float64
}

func newPlateReading(match float64, seen bool, text string) PlateReading {
	r := PlateReading{State: "not_seen", Match: max(0, match)}
	switch {
	case !seen:
	case parsePlate(text) != "":
		r.State = "read"
	case strings.TrimSpace(text) != "":
		r.State = "misread"
	default:
		r.State = "blank"
	}
	return r
}

// DetectedSongResult holds song metadata detected from a single Stage Result screen.
type DetectedSongResult struct {
	Title   string               `json:"title,omitempty"`
	Players []DetectedSongPlayer `json:"players,omitempty"`
	// OnlyChart is set for a Song Select song with a single chart to choose from, which is
	// then what every player plays.
	OnlyChart string `json:"-"`
}

// Screen identifies which game screen a frame shows.
type Screen string

const (
	ScreenUnknown    Screen = ""
	ScreenSongSelect Screen = "song_select"
	// ScreenStage means the STAGE NN indicator is visible, so a song is being played.
	ScreenStage Screen = "stage"
	// ScreenDemo is a song the idle cab plays by itself, which is never tracked.
	ScreenDemo Screen = "demo"
	// ScreenFail is either of the fail screens.
	ScreenFail Screen = "fail"
	// ScreenResult is the per-song Stage Result screen.
	ScreenResult Screen = "result"
	// ScreenPlayResult lists the songs of a set after its last song.
	ScreenPlayResult Screen = "play_result"
	// ScreenBasicSelect and ScreenBasicResult are Song Select and Stage Result without any
	// player's name, as in Basic Mode. The names also hide for a moment while a screen fades.
	ScreenBasicSelect Screen = "basic_select"
	ScreenBasicResult Screen = "basic_result"
)

// DetectionResult contains normalized player tags and optional Stage Result song metadata detected in a single frame.
type DetectionResult struct {
	Tags          []string            `json:"tags"`
	P1Tag         string              `json:"p1_tag,omitempty"`
	P2Tag         string              `json:"p2_tag,omitempty"`
	IgnoredRivals []string            `json:"ignored_rivals,omitempty"`
	IsStageResult bool                `json:"is_stage_result,omitempty"`
	Song          *DetectedSongResult `json:"song,omitempty"`
	Plates        [2]PlateReading     `json:"-"` // P1 and P2, on Stage Result.
	Screen        Screen              `json:"screen,omitempty"`
	Regions       []DebugRegion       `json:"regions,omitempty"`
	FrameDataURL  string              `json:"frame_data_url,omitempty"`
}

// SongSelectView is what can be read from a Song Select frame without OCR.
type SongSelectView struct {
	// TitleImage is the song title ready for OCR, or nil if something covers it.
	TitleImage image.Image
	// Players holds each side's chosen chart. It is empty until a chart is being chosen.
	Players []DetectedSongPlayer
	// Browsing means no song has been picked yet, so earlier choices no longer count.
	Browsing bool
	// OnlyChart is the highlighted song's chart while browsing, if it has just one. That is
	// how the channels for a single level work.
	OnlyChart string
}

// Detector inspects raw game capture frames.
type Detector interface {
	ID() string
	DisplayName() string
	// Screen identifies the screen without OCR, cheaply enough to call every second. The
	// frame may be as small as ScreenCaptureWidth x ScreenCaptureHeight.
	Screen(frame image.Image) Screen
	// ReadSongSelect reads a full size Song Select frame.
	ReadSongSelect(frame image.Image) SongSelectView
	// IsDoubles reports whether a ScreenStage frame has the layout for doubles and co-op.
	IsDoubles(frame image.Image) bool
	// ReadPlayResult reads the charts P1 and P2 played, oldest first, from a full size
	// ScreenPlayResult frame. A side is empty if it did not play or cannot be fully read.
	ReadPlayResult(frame image.Image) [2][]string
	// ReadResult reads a full size ScreenResult frame, cheaply enough to call several times
	// a second.
	ReadResult(frame image.Image) [2]ResultSide
	// Detect reads player tags and Stage Result details with OCR.
	Detect(ctx context.Context, frame image.Image, ocr OCREngine, includeDebug bool) (DetectionResult, error)
}

var (
	gameTagRe       = regexp.MustCompile(`(?i)([A-Z0-9][A-Z0-9_.-]{0,15})\s*#\s*([0-9OILSBZ]{3,5})`)
	gameTagNoHashRe = regexp.MustCompile(`(?i)^\s*([A-Z0-9][A-Z0-9_.-]{0,15})\s+([0-9OILSBZ]{4})\s*$`)
	tagNameTokenRe  = regexp.MustCompile(`(?i)([A-Z0-9][A-Z0-9_.-]{0,15})`)
	tagCodeHashRe   = regexp.MustCompile(`(?i)#\s*([0-9OILSBZ](?:\s*[0-9OILSBZ]){2,4})`)

	reservedTagWords = map[string]struct{}{
		"FREE": {}, "PLAY": {}, "GUEST": {}, "INSERT": {}, "COIN": {},
		"PRESS": {}, "START": {}, "STAGE": {}, "SELECT": {}, "SONG": {},
		"RESULT": {}, "RIVAL": {},
	}

	registeredDetectors = map[string]Detector{
		GamePIUPhoenix2: piuPhoenix2Detector{},
	}
)

// SupportedGames returns the list of registered game detection profiles sorted by display name.
func SupportedGames() []GameProfile {
	out := make([]GameProfile, 0, len(registeredDetectors))
	for _, det := range registeredDetectors {
		out = append(out, GameProfile{ID: det.ID(), Name: det.DisplayName()})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// IsValidGameType reports whether id is empty (disabled) or matches a registered detector.
func IsValidGameType(id string) bool {
	s := strings.TrimSpace(strings.ToLower(id))
	if s == "" {
		return true
	}
	_, ok := registeredDetectors[s]
	return ok
}

// ForGame returns the detector registered for gameType.
func ForGame(gameType string) (Detector, bool) {
	det, ok := registeredDetectors[strings.TrimSpace(strings.ToLower(gameType))]
	return det, ok
}

// ExtractGameTag finds and normalizes the first AMPass-style tag (NAME#NNNN) in OCR text.
// Common OCR lookalikes in the numeric discriminator (O->0, I/l->1, Z->2, S->5, B->8)
// are corrected. Returns "" if no tag with a valid numeric discriminator is present.
func ExtractGameTag(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	m := gameTagRe.FindStringSubmatch(cleaned)
	if len(m) != 3 {
		return ""
	}
	digits := normalizeOCRDigits(m[2])
	if digits == "" {
		return ""
	}
	return strings.ToUpper(m[1]) + "#" + digits
}

// extractTagWithFallback resolves an AMPass tag from a full tag-plate OCR read and an
// optional isolated #NNNN discriminator crop OCR read (used when OCR reads the larger
// player name cleanly but drops the smaller gray #NNNN suffix).
func extractTagWithFallback(fullText, codeText string) (tag string, usedCode bool) {
	if t := ExtractGameTag(fullText); t != "" {
		return t, false
	}
	if m := gameTagNoHashRe.FindStringSubmatch(strings.TrimSpace(fullText)); len(m) == 3 {
		name := strings.ToUpper(m[1])
		if isValidTagName(name) {
			if digits := normalizeOCRDigits(m[2]); digits != "" {
				return name + "#" + digits, false
			}
		}
	}
	if name := extractTagName(fullText); name != "" {
		if disc := extractTagDiscriminator(codeText); disc != "" {
			return name + "#" + disc, true
		}
	}
	return "", false
}

func isValidTagName(name string) bool {
	if name == "" {
		return false
	}
	if _, reserved := reservedTagWords[name]; reserved {
		return false
	}
	hasLetter := false
	for _, r := range name {
		if r >= 'A' && r <= 'Z' {
			hasLetter = true
			break
		}
	}
	return hasLetter
}

func extractTagName(raw string) string {
	for _, m := range tagNameTokenRe.FindAllString(strings.TrimSpace(raw), -1) {
		up := strings.ToUpper(m)
		if isValidTagName(up) {
			return up
		}
	}
	return ""
}

func extractTagDiscriminator(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := tagCodeHashRe.FindStringSubmatch(s); len(m) == 2 {
		compact := strings.ReplaceAll(strings.ReplaceAll(m[1], " ", ""), "\t", "")
		if digits := normalizeOCRDigits(compact); len(digits) >= 3 && len(digits) <= 5 {
			return digits
		}
	}
	// Strip whitespace when OCR drops '#' or reads it as a single leading symbol.
	var b strings.Builder
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			continue
		}
		b.WriteRune(r)
	}
	compact := b.String()
	if len(compact) == 4 {
		if digits := normalizeOCRDigits(compact); len(digits) == 4 {
			return digits
		}
	}
	if len(compact) == 5 {
		switch compact[0] {
		case '#', '+', '*', 't', 'T', 'f', 'F', 'H', 'h', '/', '|', 'I', 'l', '-', ':':
			if digits := normalizeOCRDigits(compact[1:]); len(digits) == 4 {
				return digits
			}
		}
	}
	return ""
}

func normalizeOCRDigits(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			b.WriteRune(r)
		case 'O', 'o':
			b.WriteByte('0')
		case 'I', 'i', 'l':
			b.WriteByte('1')
		case 'Z', 'z':
			b.WriteByte('2')
		case 'S', 's':
			b.WriteByte('5')
		case 'B', 'b':
			b.WriteByte('8')
		default:
			return ""
		}
	}
	return b.String()
}

// NormalizeGameTag trims and normalizes an admin-configured game tag.
// If it contains a #NNNN discriminator it is normalized to NAME#NNNN;
// otherwise the trimmed uppercase name is returned without spaces.
func NormalizeGameTag(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if extracted := ExtractGameTag(s); extracted != "" {
		return extracted
	}
	return strings.ToUpper(strings.ReplaceAll(s, " ", ""))
}

// TagsMatch reports whether an admin-configured game tag matches a detected tag.
// Matching is case-insensitive and ignores whitespace around '#'. If the configured
// tag omits '#NNNN', it matches the NAME prefix of the detected tag.
func TagsMatch(configured, detected string) bool {
	cfg := NormalizeGameTag(configured)
	det := NormalizeGameTag(detected)
	if cfg == "" || det == "" {
		return false
	}
	if cfg == det {
		return true
	}
	if !strings.Contains(cfg, "#") {
		if name, _, ok := strings.Cut(det, "#"); ok {
			return cfg == name
		}
	}
	return false
}
