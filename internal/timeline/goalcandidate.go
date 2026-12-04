package timeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/guaidao2/nullbyte/internal/store"
)

// SecretRedactor hides the operator's own configured secrets from tool
// summaries. It deliberately does NOT pattern-match generic token/cookie/
// password shapes: in an offensive-security tool the JWT, Cookie or admin token
// captured from the target is the loot, and it must stay visible in the console
// and subtimeline. Only configured operator values (provider api keys, the host
// auth secret, MCP credential values) are redacted.
type SecretRedactor struct {
	secrets []string
}

// minSecretRedactionLength is the explicit short-key floor. Values shorter
// than this are almost always ordinary words or flags, and masking them would
// corrupt unrelated output. Four also covers small self-hosted tokens while
// still needing a deliberate operator configuration to enter the set.
const minSecretRedactionLength = 4

// Encoded variants (URL escape, base64) are only derived from longer values.
// A short secret's encoding can be a substring of unrelated loot (a JWT, a
// cookie, a base64 query value), so its variant would damage evidence instead
// of protecting a credential.
const (
	minEncodedSecretLength = 8
	minEncodedVariantLen   = 16
)

// NewSecretRedactor builds a redactor from configured secret values. Each value
// is matched literally, plus its URL-encoded and base64 forms, because a key
// often appears encoded in a URL or in an Authorization header. Values stored
// with a Bearer/Basic/Token scheme also register the bare credential. Deltas
// such as a key split across lines cannot be reconstructed here and remain a
// documented limitation of exact-value redaction.
func NewSecretRedactor(secrets ...string) SecretRedactor {
	kept := make([]string, 0, len(secrets)*4)
	seen := map[string]bool{}
	add := func(value string) {
		value = strings.TrimSpace(value)
		if len(value) < minSecretRedactionLength || seen[value] {
			return
		}
		seen[value] = true
		kept = append(kept, value)
	}
	addVariants := func(value string) {
		if len(value) < minEncodedSecretLength {
			return
		}
		queryEscaped := url.QueryEscape(value)
		pathEscaped := url.PathEscape(value)
		for _, variant := range []string{
			queryEscaped,
			lowerPercentEscapes(queryEscaped),
			pathEscaped,
			lowerPercentEscapes(pathEscaped),
			base64.StdEncoding.EncodeToString([]byte(value)),
			base64.RawStdEncoding.EncodeToString([]byte(value)),
			base64.URLEncoding.EncodeToString([]byte(value)),
			base64.RawURLEncoding.EncodeToString([]byte(value)),
		} {
			if len(variant) >= minEncodedVariantLen {
				add(variant)
			}
		}
	}
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if len(secret) < minSecretRedactionLength {
			continue
		}
		add(secret)
		addVariants(secret)
		if bare := stripSecretScheme(secret); bare != "" {
			add(bare)
			addVariants(bare)
		}
	}
	// Redact the longest value first so a key that contains another known
	// secret is fully replaced.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })
	return SecretRedactor{secrets: kept}
}

// stripSecretScheme drops a leading Bearer/Basic/Token/Digest scheme so the
// bare credential is redacted too (a server often echoes the token alone).
func stripSecretScheme(value string) string {
	fields := strings.Fields(value)
	if len(fields) < 2 {
		return ""
	}
	switch strings.ToLower(fields[0]) {
	case "bearer", "basic", "token", "digest":
		bare := strings.TrimSpace(value[len(fields[0]):])
		if len(bare) >= minSecretRedactionLength {
			return bare
		}
	}
	return ""
}

// lowerPercentEscapes lowercases only the two hex digits of each %XX escape.
// Percent-encoding is case-insensitive, but lowercasing the whole string would
// also change the secret's own bytes and miss the encoded form.
func lowerPercentEscapes(value string) string {
	if !strings.Contains(value, "%") {
		return value
	}
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) {
			b.WriteByte('%')
			b.WriteByte(lowerHexDigit(value[i+1]))
			b.WriteByte(lowerHexDigit(value[i+2]))
			i += 2
			continue
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

func lowerHexDigit(ch byte) byte {
	if ch >= 'A' && ch <= 'F' {
		return ch + ('a' - 'A')
	}
	return ch
}

// Sanitize replaces known operator secrets and clips the result.
func (r SecretRedactor) Sanitize(text string, limit int) string {
	for _, secret := range r.secrets {
		text = strings.ReplaceAll(text, secret, "***")
	}
	return clipText(text, limit)
}

// sanitizeToolText is the legacy clip-only helper. It intentionally does not
// guess at credentials; callers that know the operator secrets use a
// SecretRedactor instead.
func sanitizeToolText(text string, limit int) string {
	return clipText(text, limit)
}

// rawTextSHA256 hashes the exact bytes a tool returned, before any clipping.
func rawTextSHA256(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// candidateFlagPattern recognises the two flag shapes the engine treats as a
// possible goal result. It is deliberately conservative: a candidate only wakes
// the planner, it never achieves the goal. The broader human-verification
// pattern lives in flags.go.
var candidateFlagPattern = regexp.MustCompile(`(?i)(?:nssctf|flag)\{[^}\s]{1,200}\}`)

func flagsIn(text string) []string {
	return candidateFlagPattern.FindAllString(text, -1)
}

func containsFlag(text string) bool {
	return candidateFlagPattern.MatchString(text)
}

// jobCandidateText returns the first flag-shaped value in a set of finding or
// evidence fields, or "" when none is present.
func jobCandidateText(fields ...string) string {
	for _, field := range fields {
		if match := candidateFlagPattern.FindString(field); match != "" {
			return match
		}
	}
	return ""
}

// AppendGoalCandidateIfNew appends a goal_candidate event unless an earlier
// candidate in the same run has the same digest. The old "one slot per run"
// design let a false positive (a README placeholder, a test flag) consume the
// single slot, so a later real flag could neither wake the planner nor stop the
// batch. Candidates are now an append-only stream keyed by the observed flag (or
// finding id), and the check + insert share a transaction so concurrent workers
// cannot append the same candidate twice.
func (s *Store) AppendGoalCandidateIfNew(ctx context.Context, event Event) (Event, bool, error) {
	if strings.TrimSpace(event.RunID) == "" {
		return Event{}, false, ErrInvalid
	}
	digest := goalCandidateDigestFromBody(event.Body)
	created := false
	err := s.st.WithTx(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT body FROM timeline_events
			WHERE run_id=? AND kind=? ORDER BY seq DESC LIMIT 500`,
			clean(event.RunID), EventGoalCandidate)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				return err
			}
			if existing := goalCandidateDigestFromBody(body); existing != "" && existing == digest {
				return nil
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		event.ID = store.NewID("event")
		event.TS = now()
		created = true
		return appendEventTx(tx, &event)
	})
	if err != nil {
		return Event{}, false, err
	}
	return event, created, nil
}

// goalCandidateDigestFromBody reads the digest from a candidate event payload.
// A legacy body without a digest is its own key, so it still dedupes against
// itself but cannot collide with new candidates.
func goalCandidateDigestFromBody(body string) string {
	var payload struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil || strings.TrimSpace(payload.Digest) == "" {
		return strings.TrimSpace(body)
	}
	return payload.Digest
}

// LatestGoalCandidate returns the newest goal_candidate event, or ErrNotFound.
func (s *Store) LatestGoalCandidate(ctx context.Context, runID string) (Event, error) {
	events, err := s.List(ctx, runID, Filter{Kinds: []string{EventGoalCandidate}, Limit: 1})
	if err != nil {
		return Event{}, err
	}
	if len(events) == 0 {
		return Event{}, ErrNotFound
	}
	return events[0], nil
}

// goalCandidateBody is the machine-readable payload of the event. The planner
// reads it as a hint; it is not an achievement record.
func goalCandidateBody(assignmentID, findingID, flag string) string {
	flag = sanitizeToolText(flag, 300)
	digest := goalCandidateDigest(flag, findingID)
	return fmt.Sprintf(`{"assignmentId":%q,"findingId":%q,"flag":%q,"digest":%q}`,
		assignmentID, findingID, flag, digest)
}

// goalCandidateDigest keys a candidate by the observed flag when there is one;
// an evidence-less result finding is keyed by its finding id.
func goalCandidateDigest(flag, findingID string) string {
	key := strings.TrimSpace(flag)
	if key == "" {
		key = "finding:" + strings.TrimSpace(findingID)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
