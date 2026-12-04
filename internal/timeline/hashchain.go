package timeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
)

// The timeline hash chain is computed by the store, never by a model. Each
// event carries the sha256 of its own immutable fields plus the hash of the
// previous hashed event in the same run. Legacy rows written before the chain
// existed have an empty hash; a new row after a legacy row links to the most
// recent hashed ancestor. Once a run has a hashed event, every later event must
// be hashed, which VerifyChain enforces.

// hashEvent returns the hex digest for one event. prevHash is the hash of the
// previous hashed event, or "" for the first one. Field values are
// length-prefixed so concatenation cannot create an ambiguous preimage.
func hashEvent(prevHash string, event Event) string {
	h := sha256.New()
	writeHashField(h, prevHash)
	writeHashField(h, event.ID)
	writeHashField(h, event.RunID)
	writeHashField(h, event.TS)
	writeHashField(h, event.Actor)
	writeHashField(h, event.Kind)
	writeHashField(h, event.Target)
	writeHashField(h, event.Summary)
	writeHashField(h, event.Body)
	writeHashField(h, idsJSON(event.EvidenceIDs))
	writeHashField(h, event.FindingID)
	return hex.EncodeToString(h.Sum(nil))
}

func writeHashField(h hash.Hash, value string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}

// VerifyChain checks one run's events in ascending seq order. It returns nil
// when the retained rows are internally consistent. Legacy rows (empty hash) are
// accepted only before the first system-computed hash; a gap or mismatch inside
// the hashed region is an error. legacy_hash is audit metadata: a re-anchored
// row keeps its old digest there while its hash/prev_hash still form a real
// chain link, so only an empty hash marks a row as legacy.
func VerifyChain(events []Event) error {
	prev := ""
	hashedSeen := false
	for _, event := range events {
		if event.Hash == "" {
			// A legacy model-authored hash. It is only tolerable before the
			// chain starts; migration clears the chain fields.
			if hashedSeen {
				return fmt.Errorf("timeline: event %s has no chain hash after the chain started", event.ID)
			}
			if event.PrevHash != "" {
				return fmt.Errorf("timeline: legacy event %s has a prev_hash", event.ID)
			}
			continue
		}
		if event.PrevHash != prev {
			return fmt.Errorf("timeline: event %s prev_hash %q does not match %q", event.ID, event.PrevHash, prev)
		}
		if expected := hashEvent(prev, event); expected != event.Hash {
			return fmt.Errorf("timeline: event %s hash mismatch", event.ID)
		}
		prev = event.Hash
		hashedSeen = true
	}
	return nil
}

// genesisMetaPrefix namespaces the per-run chain-head anchor in timeline_meta.
// The key is deliberately independent of the events table: rewriting the
// run_started row (even with a recomputed self-hash and successor hashes) makes
// this anchor disagree with the row.
const genesisMetaPrefix = "genesis:"

func genesisKey(runID string) string { return genesisMetaPrefix + clean(runID) }

// VerifyChainWithGenesis checks the chain and, when the run has a genesis
// anchor, that the run_started event is still exactly the one that created the
// run. An empty anchor means a legacy run created before anchors existed: the
// chain is still verified, but no origin anchor is enforced, so old databases
// never report a false tamper.
func VerifyChainWithGenesis(events []Event, genesis string) error {
	if err := VerifyChain(events); err != nil {
		return err
	}
	if genesis == "" {
		return nil
	}
	for _, event := range events {
		if event.Kind != EventRunStarted {
			continue
		}
		if event.Hash != genesis {
			return fmt.Errorf("timeline: run %s genesis anchor mismatch: run_started %s has hash %q, anchor is %q",
				event.RunID, event.ID, event.Hash, genesis)
		}
		return nil
	}
	if len(events) == 0 {
		return fmt.Errorf("timeline: run has a genesis anchor but no events")
	}
	return fmt.Errorf("timeline: run %s has a genesis anchor but no run_started event", events[0].RunID)
}

// GenesisHash returns the run's recorded chain-head anchor, or "" for a legacy
// run created before anchors were recorded.
func (s *Store) GenesisHash(ctx context.Context, runID string) (string, error) {
	var value string
	err := s.st.DB.QueryRowContext(ctx, `SELECT value FROM timeline_meta WHERE key=?`, genesisKey(runID)).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("timeline: read genesis anchor: %w", err)
	}
	return value, nil
}

// hashMigrationRow is one timeline_events row read by the upgrade migration.
type hashMigrationRow struct {
	id, runID, ts, actor, kind, target, summary, body, evidence, findingID string
	prevHash, hash, legacyHash                                             string
}

// hashMigrationUpdate is a pending row rewrite.
type hashMigrationUpdate struct {
	id, prevHash, hash, legacyHash string
}

// hashMigrationMetaKey records that the one-time legacy-hash upgrade committed.
// Once set, timeline.New never scans the events table again.
const hashMigrationMetaKey = "hash_chain_migration_v1"

func (s *Store) hashMigrationDone() (bool, error) {
	var value string
	err := s.st.DB.QueryRow(`SELECT value FROM timeline_meta WHERE key=?`, hashMigrationMetaKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("timeline: read hash migration marker: %w", err)
	}
	return value == "1", nil
}

func (s *Store) markHashMigrationDone() error {
	if _, err := s.st.DB.Exec(`INSERT INTO timeline_meta(key, value) VALUES(?, '1')
		ON CONFLICT(key) DO UPDATE SET value='1'`, hashMigrationMetaKey); err != nil {
		return fmt.Errorf("timeline: write hash migration marker: %w", err)
	}
	return nil
}

// migrateLegacyEventHashes moves every pre-chain, model-authored hash out of the
// chain fields. A non-empty hash is genuine only when it equals
// hashEvent(prev_hash, event); that check is immune to the value's shape, so a
// model-supplied 64-char lowercase hex digest is migrated like any other legacy
// value.
//
// Re-anchoring is deliberately narrow. The upgrade may only rewrite the legacy
// prefix: the rows before the first verifiably linked chain segment. There are
// two such rewrites:
//   - demote an unverifiable hash to legacy_hash and clear hash/prev_hash;
//   - re-anchor a genuine-looking link whose declared prev_hash is the demoted
//     legacy origin (87290fa appended real events on top of an unmigrated
//     origin). Only that dependency chain is rewritten, each row's old hash is
//     stored in legacy_hash, and rewriting stops at the first row that already
//     links to the current verified hash.
//
// Once a row verifiably continues the current chain, no earlier or later row is
// recomputed again: a mismatch inside the hashed region is tamper evidence and
// is left exactly as found. This is what keeps the migration from laundering a
// tampered middle event.
func (s *Store) migrateLegacyEventHashes() error {
	rows, err := s.st.DB.Query(`SELECT id, run_id, ts, actor, kind, target, summary,
		body, evidence_ids, finding_id, prev_hash, hash, legacy_hash
		FROM timeline_events ORDER BY run_id, seq`)
	if err != nil {
		return fmt.Errorf("timeline: read events for hash migration: %w", err)
	}
	var all []hashMigrationRow
	for rows.Next() {
		var row hashMigrationRow
		if err := rows.Scan(&row.id, &row.runID, &row.ts, &row.actor, &row.kind,
			&row.target, &row.summary, &row.body, &row.evidence, &row.findingID,
			&row.prevHash, &row.hash, &row.legacyHash); err != nil {
			_ = rows.Close()
			return fmt.Errorf("timeline: scan event for hash migration: %w", err)
		}
		all = append(all, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("timeline: read events for hash migration: %w", err)
	}
	_ = rows.Close()

	updates := make([]hashMigrationUpdate, 0)
	for start := 0; start < len(all); {
		end := start
		for end < len(all) && all[end].runID == all[start].runID {
			end++
		}
		prev := ""
		hashedSeen := false
		// reanchoring is true while we are still rewriting the chain that was
		// hung off a demoted legacy origin. prevOriginalHash is the previous
		// row's hash before rewriting, which is what the next pre-migration
		// row points at.
		reanchoring := false
		prevOriginalHash := ""
		for i := start; i < end; i++ {
			row := all[i]
			if row.hash == "" {
				// Already legacy. Before the chain starts, normalise the
				// chain fields so VerifyChain's legacy prefix rule holds. A
				// legacy row inside the hashed region is left untouched as a
				// gap and ends any re-anchor region.
				if !hashedSeen && row.prevHash != "" {
					updates = append(updates, hashMigrationUpdate{id: row.id, legacyHash: row.legacyHash})
				}
				if hashedSeen {
					reanchoring = false
				}
				prevOriginalHash = row.legacyHash
				continue
			}
			event := Event{
				ID: row.id, RunID: row.runID, TS: row.ts, Actor: row.actor,
				Kind: row.kind, Target: row.target, Summary: row.summary, Body: row.body,
				EvidenceIDs: parseIDs(row.evidence), FindingID: row.findingID,
			}
			selfConsistent := hashEvent(row.prevHash, event) == row.hash
			if !hashedSeen {
				if !selfConsistent {
					// Model-authored (or otherwise unverifiable) digest: keep
					// it for audit but never as a chain link.
					legacy := row.legacyHash
					if legacy == "" {
						legacy = row.hash
					}
					updates = append(updates, hashMigrationUpdate{id: row.id, legacyHash: legacy})
					prevOriginalHash = row.hash
					continue
				}
				if row.prevHash == "" {
					// A genuine chain starts here; nothing to rewrite.
					hashedSeen = true
					reanchoring = false
					prev = row.hash
					prevOriginalHash = row.hash
					continue
				}
				// A genuine link anchored to a demoted legacy hash: re-anchor
				// it at the start of the chain, preserving the old digest.
				newHash := hashEvent(prev, event)
				legacy := row.legacyHash
				if legacy == "" {
					legacy = row.hash
				}
				updates = append(updates, hashMigrationUpdate{id: row.id, prevHash: prev, hash: newHash, legacyHash: legacy})
				hashedSeen = true
				reanchoring = true
				prev = newHash
				prevOriginalHash = row.hash
				continue
			}
			if selfConsistent && row.prevHash == prev {
				// Already a verified chain link: never recompute it or any
				// successor. Re-anchoring (if any) ends here.
				reanchoring = false
				prev = row.hash
				prevOriginalHash = row.hash
				continue
			}
			if reanchoring && selfConsistent && row.prevHash == prevOriginalHash {
				// The next row of the pre-migration chain we just re-anchored:
				// rewrite it only to keep the repaired chain contiguous, and
				// preserve its old digest for audit.
				newHash := hashEvent(prev, event)
				legacy := row.legacyHash
				if legacy == "" {
					legacy = row.hash
				}
				updates = append(updates, hashMigrationUpdate{id: row.id, prevHash: prev, hash: newHash, legacyHash: legacy})
				prev = newHash
				prevOriginalHash = row.hash
				continue
			}
			// A hash that does not continue the verified chain is tamper
			// evidence. Keep it untouched and stop rewriting this run.
			reanchoring = false
			prevOriginalHash = row.hash
		}
		start = end
	}
	if len(updates) == 0 {
		return nil
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		statement, err := tx.Prepare(`UPDATE timeline_events
			SET prev_hash=?, hash=?, legacy_hash=? WHERE id=?`)
		if err != nil {
			return fmt.Errorf("timeline: prepare hash migration: %w", err)
		}
		defer statement.Close()
		for _, update := range updates {
			if _, err := statement.Exec(update.prevHash, update.hash, update.legacyHash, update.id); err != nil {
				return fmt.Errorf("timeline: migrate hash for %s: %w", update.id, err)
			}
		}
		return nil
	})
}

// VerifyHashChain loads the run's timeline in order and verifies the chain plus
// its genesis anchor. It is the store-level entry point used by tests and the
// audit path. The read is raw: verification must never see a display-time
// [unverified] marker, because hashEvent hashes the stored Summary/Body bytes.
func (s *Store) VerifyHashChain(ctx context.Context, runID string) error {
	events, err := s.listRaw(ctx, runID, Filter{})
	if err != nil {
		return err
	}
	genesis, err := s.GenesisHash(ctx, runID)
	if err != nil {
		return err
	}
	return VerifyChainWithGenesis(events, genesis)
}
