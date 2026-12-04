package timeline

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// flagPattern matches the common `flag{...}` / `FLAG{...}` shape used by CTF
// challenges. It deliberately requires the word "flag" somewhere in the token
// so ordinary JSON or URLs with braces are not reported as captured flags.
var flagPattern = regexp.MustCompile(`(?i)\b[a-z0-9_]{0,16}flag[a-z0-9_]{0,16}\{[^{}\s]{1,200}\}`)

// Conclusion provenance. A tool-less conclusion cannot add evidence, so its
// asset/lead/negative findings are durable memory, not proof. They are stored
// with StatusOpen plus this marker in Data, which lets the planner render them
// as unverified leads and keeps their flag-shaped text out of CapturedFlags.
const (
	findingDataProvenance       = "provenance"
	findingProvenanceConclusion = "conclusion"
	// findingProvenancePlanner marks a finding authored by the planner. It has
	// no executing assignment, cannot own evidence, and therefore reads
	// unverified. The planner cannot clear this marker: the orchestrator sets it
	// after the plan is returned.
	findingProvenancePlanner = "planner"

	// One label for every unverified fact. A conclusion and an ordinary
	// evidence-less finding are both unverified leads; the reader does not need
	// a second spelling to distinguish them.
	findingUnverifiedLabel = "[unverified] "

	findingVerificationVerified     = "verified"
	findingVerificationUnverified   = "unverified"
	findingEventUnverifiedPrefix    = "[unverified] "
	findingEventUnverifiedBodyLabel = "[unverified] this finding has no evidence; it is not a confirmed fact.\n"
)

// findingIsUnverifiedConclusion reports whether a finding came from a
// tool-less conclusion rather than from a run that observed and evidenced the
// target. Data is a model-controlled map, so this marker can only ever make a
// finding less authoritative, never more.
func findingIsUnverifiedConclusion(finding Finding) bool {
	return strings.EqualFold(strings.TrimSpace(finding.Data[findingDataProvenance]), findingProvenanceConclusion)
}

// findingHasEvidence reports whether a finding cites at least one non-empty
// evidence id. It is the structural half of verification; the store-aware
// evidenceFacts.findingVerified also resolves each id to a real evidence event
// on the same run.
func findingHasEvidence(finding Finding) bool {
	for _, id := range finding.EvidenceIDs {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

// findingIsUnverified is the structural rule: a conclusion finding, a finding
// with no source assignment (no provable ownership), or any finding without an
// evidence id is unverified. Read paths upgrade this with the store-aware
// evidence check, so a bogus evidence id also reads unverified.
func findingIsUnverified(finding Finding) bool {
	if findingIsUnverifiedConclusion(finding) {
		return true
	}
	if strings.TrimSpace(finding.SourceAssignmentID) == "" {
		return true
	}
	return !findingHasEvidence(finding)
}

// findingVerification returns the structural verification state. Store reads
// overwrite it from the resolved evidence view.
func findingVerification(finding Finding) string {
	if findingIsUnverified(finding) {
		return findingVerificationUnverified
	}
	return findingVerificationVerified
}

// markFindingUnverifiedConclusion stamps a conclusion finding with its
// provenance without discarding any model-supplied data keys. The map is copied
// because the draft may still be owned by the caller.
func markFindingUnverifiedConclusion(finding Finding) Finding {
	data := make(map[string]string, len(finding.Data)+1)
	for key, value := range finding.Data {
		data[key] = value
	}
	data[findingDataProvenance] = findingProvenanceConclusion
	finding.Data = data
	return finding
}

// markFindingPlannerProvenance strips any model-supplied source assignment and
// labels the finding as planner-authored. The planner does not execute work, so
// it cannot claim ownership of a worker's evidence; the read path treats the
// finding as an unverified lead while still displaying its cited evidence.
func markFindingPlannerProvenance(finding Finding) Finding {
	data := make(map[string]string, len(finding.Data)+1)
	for key, value := range finding.Data {
		data[key] = value
	}
	data[findingDataProvenance] = findingProvenancePlanner
	finding.Data = data
	finding.SourceAssignmentID = ""
	return finding
}

// findingPlannerLabel marks a finding that the planner or worker must not read
// as proof. It trusts the derived Unverified flag when a store read set it and
// otherwise falls back to the structural rule, so hand-built Findings in tests
// and prompt rendering stay conservative.
func findingPlannerLabel(finding Finding) string {
	if finding.Unverified || findingIsUnverified(finding) {
		return findingUnverifiedLabel
	}
	return ""
}

// unverifiedFindingLabels maps finding ids to the label their linked
// main-timeline EventFinding should render.
func unverifiedFindingLabels(findings []Finding) map[string]string {
	labels := map[string]string{}
	for _, finding := range findings {
		if label := findingPlannerLabel(finding); label != "" {
			labels[finding.ID] = label
		}
	}
	return labels
}

// eventFindingLabel returns a label for a main-timeline finding event when its
// linked finding is unverified. Events written by this build already carry the
// prefix in Summary; the derived Event.Unverified field and the map cover legacy
// rows. The event text itself is never rewritten on read.
func eventFindingLabel(event Event, labels map[string]string) string {
	if event.Kind != EventFinding || event.FindingID == "" {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(event.Summary), "[unverified") ||
		strings.HasPrefix(strings.TrimSpace(event.Body), "[unverified") {
		return ""
	}
	if event.Unverified {
		return findingUnverifiedLabel
	}
	return labels[event.FindingID]
}

// displayEvent is the presentation copy used by prompts, the timeline tool and
// the console/API. It adds the [unverified] text marker for a legacy event that
// has only the derived flag; the stored Event.Summary/Body stay raw so the hash
// chain is computed over exactly what was written.
func displayEvent(event Event) Event {
	if !event.Unverified {
		return event
	}
	if !strings.HasPrefix(strings.TrimSpace(event.Summary), "[unverified") {
		event.Summary = findingEventUnverifiedPrefix + event.Summary
	}
	if event.Body != "" && !strings.HasPrefix(strings.TrimSpace(event.Body), "[unverified") {
		event.Body = findingEventUnverifiedBodyLabel + event.Body
	}
	return event
}

// DisplayEvent returns the presentation copy of one event. Callers in the
// server/tool layers use it instead of mutating the stored read model.
func DisplayEvent(event Event) Event { return displayEvent(event) }

// DisplayEvents returns presentation copies of a batch of events.
func DisplayEvents(events []Event) []Event {
	out := make([]Event, len(events))
	for i, event := range events {
		out[i] = displayEvent(event)
	}
	return out
}

// evidenceFacts is the resolved evidence view for one read on a single run.
// Every verification decision in the package goes through it: a finding or
// message may only be treated as verified when each cited id names a real
// EventEvidence event in this run (see findingVerified).
type evidenceFacts struct {
	events map[string]Event
}

// sqlInChunk is the fixed batch size for `IN (...)` lookups. SQLite builds have
// a variable limit (modernc commonly allows 32766, but the floor is much
// lower), so every id list is split into chunks of this size instead of being
// sent as one statement. It is a constant, not configuration, because the
// limit is a database property rather than a tuning knob.
const sqlInChunk = 500

// chunkIDs splits ids into slices of at most sqlInChunk entries. The input is
// copied into the result only by reference; callers never mutate it.
func chunkIDs(ids []string) [][]string {
	if len(ids) == 0 {
		return nil
	}
	chunks := make([][]string, 0, (len(ids)+sqlInChunk-1)/sqlInChunk)
	for start := 0; start < len(ids); start += sqlInChunk {
		end := start + sqlInChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[start:end])
	}
	return chunks
}

// evidenceIDsValid reports whether a non-empty list of evidence ids resolves to
// same-run EventEvidence events. Any dangling or non-evidence id invalidates the
// whole citation.
func (f evidenceFacts) evidenceIDsValid(ids []string) bool {
	found := false
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		event, ok := f.events[id]
		if !ok || event.Kind != EventEvidence {
			return false
		}
		found = true
	}
	return found
}

// evidenceOwnedByFinding reports whether an evidence event belongs to a
// finding. An explicit finding_id wins. A worker finding must otherwise cite
// evidence from its own source assignment through the persisted
// assignment_id. Legacy rows without assignment_id have no provable owner: the
// worker slot that claimed an assignment is reused across assignments, so
// `assignment.worker == event.actor` cannot distinguish two assignments run by
// the same slot. Such a row is only attributed when it carries an explicit
// finding_id; otherwise the finding reads unverified (the evidence row itself
// is still shown, it just does not confirm anyone's claim).
//
// A finding with no source assignment has no provable owner at all. Planner
// findings are exactly that: the planner never executes the work, so it cannot
// attest that any evidence row is its own. Such a finding is a lead, not an
// evidence-linked fact, and reads unverified even when it cites real same-run
// evidence. Orchestrator.RunOnce clears any model-supplied source so a planner
// cannot claim a worker's assignment.
func (f evidenceFacts) evidenceOwnedByFinding(finding Finding, event Event) bool {
	if event.FindingID != "" {
		return event.FindingID == finding.ID
	}
	if finding.SourceAssignmentID == "" {
		return false
	}
	return event.AssignmentID != "" && event.AssignmentID == finding.SourceAssignmentID
}

// proofDataKeyParts lists Data key fragments that look like a verbatim proof
// claim. The list is only used by the advisory proof hint (findingProofHint);
// it never decides verification. A CTF flag, a credential, a hash or an output
// marker is still just a hint that a human/planner may compare against the
// cited evidence.
var proofDataKeyParts = []string{"flag", "proof", "credential", "password", "secret", "token", "hash", "marker"}

// findingDeclaredProofs returns the verbatim proof-shaped strings a finding
// claims in its own narrative or Data. The result feeds a display hint only:
// evidence-linked verification is deliberately independent of proof strings,
// because semantic support is judged by the planner or a human, not by a
// substring test.
func findingDeclaredProofs(finding Finding) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		out = append(out, value)
	}
	for _, text := range []string{finding.Title, finding.Summary, finding.Detail, finding.Body} {
		for _, match := range flagPattern.FindAllString(text, -1) {
			add(match)
		}
	}
	for key, value := range finding.Data {
		lower := strings.ToLower(key)
		for _, part := range proofDataKeyParts {
			if strings.Contains(lower, part) {
				add(value)
				break
			}
		}
	}
	return out
}

// findingProofHint compares the proof-shaped strings a finding claims with the
// text of the evidence it cites and reports the result as a non-gating hint.
// "Not found" is not a verdict: the evidence may support the finding in a
// different form (a parsed hash, a derived value, a summarized observation), so
// the caller must never turn this into an unverified downgrade.
func (f evidenceFacts) findingProofHint(finding Finding) (bool, string) {
	proofs := findingDeclaredProofs(finding)
	if len(proofs) == 0 {
		return false, ""
	}
	var cited strings.Builder
	for _, raw := range finding.EvidenceIDs {
		event, ok := f.events[strings.TrimSpace(raw)]
		if !ok {
			continue
		}
		cited.WriteString(event.Summary)
		cited.WriteString("\n")
		cited.WriteString(event.Body)
		cited.WriteString("\n")
	}
	citedText := cited.String()
	missing := make([]string, 0, len(proofs))
	for _, proof := range proofs {
		if !strings.Contains(citedText, proof) {
			missing = append(missing, proof)
		}
	}
	if len(missing) == 0 {
		return true, "declared proof string(s) found verbatim in cited evidence (advisory only)"
	}
	return false, "declared proof string(s) not found verbatim in cited evidence, e.g. " +
		clipText(strings.Join(missing, ", "), 200) + " (advisory only; verification is evidence-linked)"
}

// findingVerified is the single verified predicate: a finding is verified when
// every evidence id it cites resolves to a real same-run EventEvidence event
// owned by the finding's source assignment (or linked by finding_id). This is
// evidence-linked provenance, not semantic entailment: proof-shaped strings in
// the narrative or Data are surfaced as finding.ProofMatch/ProofNote hints and
// never downgrade the result.
func (f evidenceFacts) findingVerified(finding Finding) bool {
	if findingIsUnverifiedConclusion(finding) {
		return false
	}
	found := false
	for _, raw := range finding.EvidenceIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		event, ok := f.events[id]
		if !ok || event.Kind != EventEvidence {
			return false
		}
		if !f.evidenceOwnedByFinding(finding, event) {
			return false
		}
		found = true
	}
	return found
}

// messageEvidenceBacked reports whether every cited id resolves to a real
// same-run EventEvidence event. It is provenance, not truth: the ids exist,
// but nothing shows the message text is supported by them.
func (f evidenceFacts) messageEvidenceBacked(message Message) bool {
	return f.evidenceIDsValid(message.EvidenceIDs)
}

// messageAdoptedByVerifiedFinding reports whether every cited evidence id is
// also cited by a verified finding. Only then is a coordination message allowed
// to lose its [unverified] marker: the claim has been adopted into a verified
// fact, so the evidence is no longer just "some real observation somewhere".
func messageAdoptedByVerifiedFinding(message Message, verifiedEvidence map[string]bool) bool {
	if len(message.EvidenceIDs) == 0 {
		return false
	}
	for _, raw := range message.EvidenceIDs {
		id := strings.TrimSpace(raw)
		if id == "" || !verifiedEvidence[id] {
			return false
		}
	}
	return true
}

// stampFindingWithFacts fills the derived verification fields plus the
// non-gating proof hint from the resolved evidence view. It never changes any
// stored text and never derives verification from a proof substring.
func stampFindingWithFacts(finding *Finding, facts evidenceFacts) {
	finding.ProofMatch, finding.ProofNote = facts.findingProofHint(*finding)
	if facts.findingVerified(*finding) {
		finding.Verification = findingVerificationVerified
		finding.Unverified = false
		return
	}
	finding.Verification = findingVerificationUnverified
	finding.Unverified = true
}

// stampFindingsVerification fills the derived fields on a batch of findings
// with one evidence query. It is the only place a Finding gets its
// verification state on read; AddFinding uses the same facts path before the
// write.
func (s *Store) stampFindingsVerification(ctx context.Context, runID string, findings []Finding) error {
	if len(findings) == 0 {
		return nil
	}
	facts, err := s.evidenceFactsForFindings(ctx, runID, findings, nil)
	if err != nil {
		return err
	}
	for i := range findings {
		stampFindingWithFacts(&findings[i], facts)
	}
	return nil
}

// stampMessagesVerification marks a message page. Unverified means the message
// text is not adopted by a verified finding; EvidenceBacked separately records
// whether the cited ids are real evidence rows. The two are deliberately not
// merged: "cites real evidence" is not "text is supported".
func (s *Store) stampMessagesVerification(ctx context.Context, runID string, messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	facts, err := s.evidenceFactsForMessages(ctx, runID, messages)
	if err != nil {
		return err
	}
	// Only a message that cites something can possibly carry an adoption set;
	// skip the full finding read for the common no-evidence page.
	verifiedEvidence := map[string]bool{}
	for _, message := range messages {
		if len(message.EvidenceIDs) == 0 {
			continue
		}
		verifiedEvidence, err = s.verifiedFindingEvidenceIDs(ctx, runID)
		if err != nil {
			return err
		}
		break
	}
	for i := range messages {
		stampMessageWithFacts(&messages[i], facts, verifiedEvidence)
	}
	return nil
}

// verifiedFindingEvidenceIDs returns every evidence id cited by a verified
// finding on the run. Findings is already the single stamped read path, so this
// does not repeat the verification rules.
//
// The result is cached per run and keyed by a fingerprint of the finding and
// evidence shape. The team inbox polls Messages every few hundred milliseconds;
// without the cache each poll would re-read every finding on a long run. Any
// new finding or evidence row changes the fingerprint and recomputes the set.
func (s *Store) verifiedFindingEvidenceIDs(ctx context.Context, runID string) (map[string]bool, error) {
	fingerprint, err := s.evidenceGraphFingerprint(ctx, runID)
	if err != nil {
		return nil, err
	}
	s.verifiedMu.Lock()
	if entry, ok := s.verifiedCache[runID]; ok && entry.fingerprint == fingerprint {
		ids := entry.ids
		s.verifiedMu.Unlock()
		return ids, nil
	}
	s.verifiedMu.Unlock()

	findings, err := s.Findings(ctx, runID, 0)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, finding := range findings {
		if finding.Unverified {
			continue
		}
		for _, id := range finding.EvidenceIDs {
			if id = strings.TrimSpace(id); id != "" {
				ids[id] = true
			}
		}
	}
	s.verifiedMu.Lock()
	if s.verifiedCache == nil {
		s.verifiedCache = map[string]verifiedEvidenceCacheEntry{}
	}
	s.verifiedCache[runID] = verifiedEvidenceCacheEntry{fingerprint: fingerprint, ids: ids}
	s.verifiedMu.Unlock()
	return ids, nil
}

// evidenceGraphFingerprint is a cheap change detector for the cached verified
// evidence set. It counts finding rows and evidence rows and tracks their max
// sequence; both tables are append-only, so any write that can change which
// evidence a verified finding cites changes at least one component.
func (s *Store) evidenceGraphFingerprint(ctx context.Context, runID string) (string, error) {
	var findingCount, findingMax, evidenceCount, evidenceMax int64
	err := s.st.DB.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM timeline_findings WHERE run_id=?),
		(SELECT COALESCE(MAX(seq), 0) FROM timeline_findings WHERE run_id=?),
		(SELECT COUNT(*) FROM timeline_events WHERE run_id=? AND kind=?),
		(SELECT COALESCE(MAX(seq), 0) FROM timeline_events WHERE run_id=? AND kind=?)`,
		runID, runID, runID, EventEvidence, runID, EventEvidence).
		Scan(&findingCount, &findingMax, &evidenceCount, &evidenceMax)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d:%d:%d", findingCount, findingMax, evidenceCount, evidenceMax), nil
}

func stampMessageWithFacts(message *Message, facts evidenceFacts, verifiedEvidence map[string]bool) {
	message.EvidenceBacked = facts.messageEvidenceBacked(*message)
	if messageAdoptedByVerifiedFinding(*message, verifiedEvidence) {
		message.Verification = findingVerificationVerified
		message.Unverified = false
		return
	}
	message.Verification = findingVerificationUnverified
	message.Unverified = true
}

// evidenceFactsForMessages builds the evidence view for a message page.
func (s *Store) evidenceFactsForMessages(ctx context.Context, runID string, messages []Message) (evidenceFacts, error) {
	ids := make([]string, 0)
	for _, message := range messages {
		ids = append(ids, message.EvidenceIDs...)
	}
	return s.evidenceFactsForFindings(ctx, runID, nil, ids)
}

// evidenceFactsForFindings resolves the evidence ids for a read. The ids are
// split into fixed-size IN batches (sqlInChunk) so a long run cannot exceed the
// SQLite variable limit; the caller still never sees an N+1 loop.
func (s *Store) evidenceFactsForFindings(ctx context.Context, runID string, findings []Finding, extraEvidenceIDs []string) (evidenceFacts, error) {
	runID = clean(runID)
	facts := evidenceFacts{events: map[string]Event{}}
	evidenceIDs := make([]string, 0)
	seenEvidence := map[string]bool{}
	addEvidence := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seenEvidence[id] {
			return
		}
		seenEvidence[id] = true
		evidenceIDs = append(evidenceIDs, id)
	}
	for _, finding := range findings {
		for _, id := range finding.EvidenceIDs {
			addEvidence(id)
		}
	}
	for _, id := range extraEvidenceIDs {
		addEvidence(id)
	}
	for _, chunk := range chunkIDs(evidenceIDs) {
		placeholders := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, runID)
		for _, id := range chunk {
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		rows, err := s.st.DB.QueryContext(ctx, `SELECT id, run_id, actor, kind, target, finding_id, assignment_id, summary, body
			FROM timeline_events WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`)`, args...)
		if err != nil {
			return evidenceFacts{}, err
		}
		for rows.Next() {
			var event Event
			if err := rows.Scan(&event.ID, &event.RunID, &event.Actor, &event.Kind, &event.Target,
				&event.FindingID, &event.AssignmentID, &event.Summary, &event.Body); err != nil {
				rows.Close()
				return evidenceFacts{}, err
			}
			facts.events[event.ID] = event
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return evidenceFacts{}, err
		}
		// MaxOpenConns is 1 in production; close explicitly before the next
		// chunk instead of relying on a deferred close at function return.
		rows.Close()
	}
	return facts, nil
}

// findingsByIDsUnbounded resolves every named finding in fixed-size IN batches.
// Unlike FindingsByIDs it does not apply the detail-link cap: callers are
// internal read paths that must cover a whole event/search page. The batches are
// merged back into chronological (seq) order so the result keeps the same
// ordering as a single query.
func (s *Store) findingsByIDsUnbounded(ctx context.Context, runID string, ids []string) ([]Finding, error) {
	cleaned := cleanIDs(ids)
	if len(cleaned) == 0 {
		return []Finding{}, nil
	}
	type sequencedFinding struct {
		seq     int64
		finding Finding
	}
	merged := make([]sequencedFinding, 0, len(cleaned))
	for _, chunk := range chunkIDs(cleaned) {
		placeholders := make([]string, 0, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, clean(runID))
		for _, id := range chunk {
			placeholders = append(placeholders, "?")
			args = append(args, id)
		}
		rows, err := s.st.DB.QueryContext(ctx, `SELECT seq, id, run_id, ts, actor, kind, title, summary, detail,
			fact_kind, data, source_assignment_id, target, body, evidence_ids, status
			FROM timeline_findings WHERE run_id=? AND id IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY seq ASC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var seq int64
			var finding Finding
			var evidence, data string
			if err := rows.Scan(&seq, &finding.ID, &finding.RunID, &finding.TS, &finding.Actor, &finding.Kind,
				&finding.Title, &finding.Summary, &finding.Detail, &finding.FactKind, &data,
				&finding.SourceAssignmentID, &finding.Target, &finding.Body, &evidence, &finding.Status); err != nil {
				rows.Close()
				return nil, err
			}
			finding.Data = parseMap(data)
			finding.EvidenceIDs = parseIDs(evidence)
			merged = append(merged, sequencedFinding{seq: seq, finding: finding})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].seq < merged[j].seq })
	out := make([]Finding, 0, len(merged))
	for _, entry := range merged {
		out = append(out, entry.finding)
	}
	return out, nil
}

// stampEventVerification fills the derived Event.Unverified/Verification fields
// for finding events by resolving the linked findings in one IN query. It never
// rewrites Summary/Body: a legacy EventFinding gains its text marker only in the
// display layers (displayEvent/DisplayEvents), so the raw row keeps the exact
// bytes the hash chain committed to.
func (s *Store) stampEventVerification(ctx context.Context, runID string, events []Event) error {
	ids := make([]string, 0, len(events))
	seen := map[string]bool{}
	for _, event := range events {
		if event.Kind != EventFinding || event.FindingID == "" || seen[event.FindingID] {
			continue
		}
		seen[event.FindingID] = true
		ids = append(ids, event.FindingID)
	}
	if len(ids) == 0 {
		return nil
	}
	findings, err := s.findingsByIDsUnbounded(ctx, runID, ids)
	if err != nil {
		return err
	}
	facts, err := s.evidenceFactsForFindings(ctx, runID, findings, nil)
	if err != nil {
		return err
	}
	byID := make(map[string]Finding, len(findings))
	for _, finding := range findings {
		byID[finding.ID] = finding
	}
	for i := range events {
		if events[i].Kind != EventFinding {
			continue
		}
		finding, ok := byID[events[i].FindingID]
		if !ok {
			continue
		}
		if facts.findingVerified(finding) {
			events[i].Verification = findingVerificationVerified
			events[i].Unverified = false
			continue
		}
		events[i].Verification = findingVerificationUnverified
		events[i].Unverified = true
	}
	return nil
}

// verifiedFindingIDs is the shared FromFindings gate. It resolves the named
// findings with one IN query, applies the same evidence validation as every
// other read, and returns the verified ids in the caller's order. Both
// Orchestrator.validFromFindings and Store.Assign call it, so a direct Assign
// cannot bypass the unverified downgrade.
func (s *Store) verifiedFindingIDs(ctx context.Context, runID string, ids []string) ([]string, error) {
	cleaned := cleanIDs(ids)
	if len(cleaned) == 0 {
		return nil, nil
	}
	findings, err := s.findingsByIDsUnbounded(ctx, runID, cleaned)
	if err != nil {
		return nil, err
	}
	facts, err := s.evidenceFactsForFindings(ctx, runID, findings, nil)
	if err != nil {
		return nil, err
	}
	verified := map[string]bool{}
	for _, finding := range findings {
		if facts.findingVerified(finding) {
			verified[finding.ID] = true
		}
	}
	out := make([]string, 0, len(cleaned))
	for _, id := range cleaned {
		if verified[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// retainEventIDs keeps only ids that name real EventEvidence events on this
// run. It is the planner-write counterpart of the same evidence rule.
func retainEventIDs(ids []string, events map[string]Event) []string {
	if len(ids) == 0 {
		return ids
	}
	kept := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		event, ok := events[id]
		if !ok || event.Kind != EventEvidence {
			continue
		}
		kept = append(kept, id)
	}
	return kept
}

// findingCanContributeFlags was removed: flag extraction is display-only and
// no longer consults finding verification.

// CapturedFlags lists flag-shaped strings extracted from this run's raw
// EventEvidence bodies, verbatim and de-duplicated, for the human to verify on
// the platform. NullByte never submits a flag itself and never logs in to a
// scoring service.
//
// This is an extraction display, not a trust gate and not a proof: nothing here
// participates in verification (see evidenceFacts.findingVerified, which is
// evidence-linked and never flag-shaped). Only Body is scanned; Summary is a
// model/worker-written abstract, so a flag that appears only there is a claim,
// not raw observation. Finding narrative and finding.Data are deliberately not
// scanned. Rows are filtered to this run's real EventEvidence events, so a
// non-evidence row or a cross-run id cannot contribute. An uncited evidence
// body still counts because raw observation remains evidence even when no
// finding references it.
func (s *Store) CapturedFlags(ctx context.Context, runID string) ([]string, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	events, err := s.List(ctx, runID, Filter{Kinds: []string{EventEvidence}})
	if err != nil {
		return nil, err
	}
	out := []string{}
	seen := map[string]bool{}
	for _, event := range events {
		for _, match := range flagPattern.FindAllString(event.Body, -1) {
			if !seen[match] {
				seen[match] = true
				out = append(out, match)
			}
		}
	}
	return out, nil
}
