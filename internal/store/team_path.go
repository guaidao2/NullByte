package store

import (
	"strings"
)

// SafeTeamPathComponent maps a run id to the directory name used for the
// persistent team side-channel (including acks-*.jsonl). Creation and deletion
// must both use this function.
func SafeTeamPathComponent(value string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(value) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "run"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}
