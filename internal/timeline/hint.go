package timeline

import (
	"strings"
	"unicode"
)

// HintTruncatedMarker is appended when a live hint broadcast must be clipped to
// the team message limit. The finding keeps the full cleaned text.
const HintTruncatedMarker = "…[truncated]"

// CleanInlineText flattens human-provided text into a single readable line:
// CR/LF/TAB and every other control rune become spaces, then whitespace runs
// are collapsed. Unicode letters/emoji are preserved. This keeps a hint from
// injecting new Markdown lines/headings into the planner's Hints section or a
// worker inbox.
func CleanInlineText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// HintBroadcastText builds the team-message text for a cleaned hint. It always
// starts with HintBroadcastPrefix and is clipped to the hard team message
// limit, keeping a readable tail marker. The hint finding is not clipped.
func HintBroadcastText(cleaned string) string {
	prefix := []rune(HintBroadcastPrefix)
	body := []rune(cleaned)
	suffix := []rune(HintTruncatedMarker)
	maxRunes := hardMaxTeamPostRunes
	if len(prefix)+len(body) <= maxRunes {
		return HintBroadcastPrefix + cleaned
	}
	budget := maxRunes - len(prefix) - len(suffix)
	if budget < 0 {
		budget = 0
	}
	if budget > len(body) {
		budget = len(body)
	}
	return string(prefix) + string(body[:budget]) + HintTruncatedMarker
}
