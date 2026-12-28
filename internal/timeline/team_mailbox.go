package timeline

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"
)

// UndeliveredPrivateMessages returns private messages addressed to either the
// worker slot or assignment id that have not yet been written to that
// recipient's inbox. The query is independent of the broadcast cursor, so mail
// that arrived while the recipient was offline is picked up by its next
// session without replaying broadcasts or old already-delivered private mail.
func (s *Store) UndeliveredPrivateMessages(ctx context.Context, runID string, recipients []string, selfWorkerID string, limit int) ([]Message, error) {
	runID = clean(runID)
	if runID == "" {
		return nil, ErrInvalid
	}
	cleaned := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		if recipient = clean(recipient); recipient != "" {
			cleaned = append(cleaned, recipient)
		}
	}
	if len(cleaned) == 0 {
		return []Message{}, nil
	}
	if limit <= 0 || limit > teamDeliveryMaxPerInboxWindow {
		limit = teamDeliveryMaxPerInboxWindow
	}
	placeholders := make([]string, 0, len(cleaned))
	args := []any{runID, VisibilityPrivate, clean(selfWorkerID)}
	for _, recipient := range cleaned {
		placeholders = append(placeholders, "?")
		args = append(args, recipient)
	}
	args = append(args, limit)
	query := `SELECT m.seq, m.id, m.run_id, m.ts, m.actor, m.assignment_id, m.kind, m.visibility,
		m.recipient, m.text, m.evidence_ids, m.domain, m.intel_kind, m.exploitable_on_peer
		FROM timeline_messages m
		WHERE m.run_id=? AND m.visibility=? AND m.actor<>? AND m.recipient IN (` + strings.Join(placeholders, ",") + `)
		AND NOT EXISTS (
			SELECT 1 FROM timeline_team_private_delivered d
			WHERE d.run_id=m.run_id AND d.recipient=m.recipient AND d.message_seq=m.seq
		)
		ORDER BY m.seq ASC LIMIT ?`
	rows, err := s.st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var message Message
		var evidence string
		var exploitable int
		if err := rows.Scan(&message.Seq, &message.ID, &message.RunID, &message.TS,
			&message.Actor, &message.AssignmentID, &message.Kind, &message.Visibility,
			&message.Recipient, &message.Text, &evidence, &message.Domain,
			&message.IntelKind, &exploitable); err != nil {
			return nil, err
		}
		message.EvidenceIDs = parseIDs(evidence)
		message.ExploitableOnPeer = exploitable != 0
		out = append(out, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.stampMessagesVerification(ctx, runID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// privateMailClaimTTL bounds how long a crashed parent can hold a delivery
// claim. A live session keeps its claim until ack or Close; stale claims are
// reclaimed by the next session for the same recipient.
const privateMailClaimTTL = 2 * time.Minute

// ClaimPrivateMessage atomically reserves one private message for one
// recipient across processes. Delivered messages are never claimable; an
// existing claim is stealable only after its TTL expires.
func (s *Store) ClaimPrivateMessage(ctx context.Context, runID, recipient string, messageSeq int64, owner string, ttl time.Duration) (bool, error) {
	runID = clean(runID)
	recipient = clean(recipient)
	owner = strings.TrimSpace(owner)
	if runID == "" || recipient == "" || owner == "" || messageSeq <= 0 {
		return false, ErrInvalid
	}
	if ttl <= 0 {
		ttl = privateMailClaimTTL
	}
	claimed := false
	err := s.st.WithTx(func(tx *sql.Tx) error {
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM timeline_team_private_delivered
			WHERE run_id=? AND recipient=? AND message_seq=?`, runID, recipient, messageSeq).Scan(&one); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		cutoff := time.Now().Add(-ttl).UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `DELETE FROM timeline_team_private_claims
			WHERE run_id=? AND recipient=? AND message_seq=? AND claimed_at < ?`,
			runID, recipient, messageSeq, cutoff); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_private_claims
			(run_id, recipient, message_seq, owner, claimed_at) VALUES (?,?,?,?,?)`,
			runID, recipient, messageSeq, owner, now())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// ReleasePrivateClaim drops one in-flight claim owned by this session.
func (s *Store) ReleasePrivateClaim(ctx context.Context, runID, recipient string, messageSeq int64, owner string) error {
	_, err := s.st.DB.ExecContext(ctx, `DELETE FROM timeline_team_private_claims
		WHERE run_id=? AND recipient=? AND message_seq=? AND owner=?`,
		clean(runID), clean(recipient), messageSeq, strings.TrimSpace(owner))
	return err
}

// ReleasePrivateClaims drops every still-unacked claim owned by a session.
func (s *Store) ReleasePrivateClaims(ctx context.Context, runID, owner string) error {
	_, err := s.st.DB.ExecContext(ctx, `DELETE FROM timeline_team_private_claims
		WHERE run_id=? AND owner=?`, clean(runID), strings.TrimSpace(owner))
	return err
}

// VerifyPrivateAck checks that an ack's id/seq/recipient really name a
// private message in this run. Workers cannot mark another recipient's mail.
func (s *Store) VerifyPrivateAck(ctx context.Context, runID, id string, messageSeq int64, recipient string) bool {
	runID = clean(runID)
	id = clean(id)
	recipient = clean(recipient)
	if runID == "" || id == "" || recipient == "" || messageSeq <= 0 {
		return false
	}
	var one int
	err := s.st.DB.QueryRowContext(ctx, `SELECT 1 FROM timeline_messages
		WHERE run_id=? AND id=? AND seq=? AND recipient=? AND visibility=?`,
		runID, id, messageSeq, recipient, VisibilityPrivate).Scan(&one)
	return err == nil
}

// RenewPrivateClaims refreshes all in-flight claims owned by one session. The
// parent calls it on every inbox tick so a long LLM/tool call does not let the
// TTL expire and another session steal the message.
func (s *Store) RenewPrivateClaims(ctx context.Context, runID, owner string) error {
	owner = strings.TrimSpace(owner)
	if clean(runID) == "" || owner == "" {
		return ErrInvalid
	}
	_, err := s.st.DB.ExecContext(ctx, `UPDATE timeline_team_private_claims SET claimed_at=?
		WHERE run_id=? AND owner=?`, now(), clean(runID), owner)
	return err
}

// MarkPrivateDeliveredByOwner records an ack only if the acking session still
// owns the claim. A late ack from an old owner is rejected and cannot delete a
// newer owner's claim or mark the message delivered.
func (s *Store) MarkPrivateDeliveredByOwner(ctx context.Context, runID, recipient string, messageSeq int64, owner string) error {
	runID = clean(runID)
	recipient = clean(recipient)
	owner = strings.TrimSpace(owner)
	if runID == "" || recipient == "" || messageSeq <= 0 || owner == "" {
		return ErrInvalid
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT owner FROM timeline_team_private_claims
			WHERE run_id=? AND recipient=? AND message_seq=?`, runID, recipient, messageSeq).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			// No live claim: the ack is still validated by recipient/id/seq.
			// This covers a session closed after writing its ack but before
			// the parent could mark it; it must not stay pending forever.
			_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_private_delivered
				(run_id, recipient, message_seq, delivered_at) VALUES (?,?,?,?)`,
				runID, recipient, messageSeq, now())
			return err
		}
		if err != nil {
			return err
		}
		if current != owner {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_private_delivered
			(run_id, recipient, message_seq, delivered_at) VALUES (?,?,?,?)`,
			runID, recipient, messageSeq, now()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM timeline_team_private_claims
			WHERE run_id=? AND recipient=? AND message_seq=? AND owner=?`, runID, recipient, messageSeq, owner)
		return err
	})
}

// MarkPrivateDelivered records one rendered/acked private message and removes
// its claim. INSERT OR IGNORE makes retries idempotent. Session acks use
// MarkPrivateDeliveredByOwner; this unvalidated form is for administrative
// backfill and tests.
func (s *Store) MarkPrivateDelivered(ctx context.Context, runID, recipient string, messageSeq int64) error {
	runID = clean(runID)
	recipient = clean(recipient)
	if runID == "" || recipient == "" || messageSeq <= 0 {
		return ErrInvalid
	}
	return s.st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO timeline_team_private_delivered
			(run_id, recipient, message_seq, delivered_at) VALUES (?,?,?,?)`,
			runID, recipient, messageSeq, now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM timeline_team_private_claims
			WHERE run_id=? AND recipient=? AND message_seq=?`, runID, recipient, messageSeq)
		return err
	})
}

// privateMailLocks serializes private-inbox delivery per (run, recipient)
// within the parent process. A lock is held until the session closes; if the
// session ends before the worker acks, the lock is released and the next
// session for the same recipient redelivers the still-unacked messages.
var privateMailLocks sync.Map

func privateMailLock(runID, recipient string) *sync.Mutex {
	key := clean(runID) + "\x00" + clean(recipient)
	value, _ := privateMailLocks.LoadOrStore(key, &sync.Mutex{})
	return value.(*sync.Mutex)
}

type privateAck struct {
	ID        string `json:"id"`
	Seq       int64  `json:"seq"`
	Recipient string `json:"recipient"`
}

// flushAcks consumes the worker's ack stream and records delivered only after
// the worker rendered those private entries. On a mark error the offset is not
// advanced, so the same ack is retried next window (Mark is idempotent).
func (s *teamSession) flushAcks(ctx context.Context) error {
	if s == nil || s.channel == nil || strings.TrimSpace(s.channel.AckPath) == "" {
		return nil
	}
	data, err := os.ReadFile(s.channel.AckPath)
	if err != nil {
		return nil
	}
	if int64(len(data)) < s.ackOffset {
		s.ackOffset = 0
	}
	if int64(len(data)) <= s.ackOffset {
		return nil
	}
	chunk := data[s.ackOffset:]
	lastNewline := bytes.LastIndexByte(chunk, '\n')
	if lastNewline < 0 {
		return nil
	}
	chunk = chunk[:lastNewline+1]
	for _, raw := range bytes.Split(chunk, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var ack privateAck
		if err := json.Unmarshal(line, &ack); err != nil {
			// At-least-once tradeoff: a malformed line is quarantined by
			// skipping it (and recording a note), so the stream cannot wedge.
			// The corresponding message was never marked delivered and may be
			// redelivered; it is never lost.
			s.note("malformed private ack ignored: " + err.Error())
			s.ackOffset += int64(len(raw)) + 1
			continue
		}
		if ack.Recipient != s.channel.WorkerID && ack.Recipient != s.channel.AssignmentID {
			s.note("foreign private ack ignored")
			s.ackOffset += int64(len(raw)) + 1
			continue
		}
		if ack.ID == "" || ack.Seq <= 0 || !s.store.VerifyPrivateAck(ctx, s.channel.RunID, ack.ID, ack.Seq, ack.Recipient) {
			s.note("private ack does not match a private message")
			s.ackOffset += int64(len(raw)) + 1
			continue
		}
		if err := s.store.MarkPrivateDeliveredByOwner(ctx, s.channel.RunID, ack.Recipient, ack.Seq, s.claimOwner); err != nil {
			if errors.Is(err, ErrConflict) {
				s.note("stale private ack ignored")
				s.ackOffset += int64(len(raw)) + 1
				continue
			}
			return err
		}
		delete(s.inboxedPrivate, ack.ID)
		s.ackOffset += int64(len(raw)) + 1
	}
	return nil
}

func (s *teamSession) releasePrivateLocks() {
	for _, lock := range s.heldPrivateLocks {
		lock.Unlock()
	}
	s.heldPrivateLocks = map[string]*sync.Mutex{}
}
