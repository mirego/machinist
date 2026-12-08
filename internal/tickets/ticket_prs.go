package tickets

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

const ticketPRColumns = `ticket_id,repo,COALESCE(base_branch,''),pr_number,COALESCE(pr_state,''),pr_state_at,pr_opened_at,merged_at,COALESCE(merge_sha,''),COALESCE(shipping,''),COALESCE(merge_gate_decision,''),COALESCE(merge_gate_risk,''),COALESCE(merge_gate_reason,''),COALESCE(steward_retries,0)`

func scanTicketPR(row scanner) (TicketPR, error) {
	var pr TicketPR
	var stateAt, openedAt, mergedAt sql.NullString
	if err := row.Scan(
		&pr.TicketID,
		&pr.Repo,
		&pr.BaseBranch,
		&pr.Number,
		&pr.State,
		&stateAt,
		&openedAt,
		&mergedAt,
		&pr.MergeSHA,
		&pr.Shipping,
		&pr.MergeGateDecision,
		&pr.MergeGateRisk,
		&pr.MergeGateReason,
		&pr.StewardRetries,
	); err != nil {
		return TicketPR{}, err
	}
	pr.StateAt = parseTime(stateAt)
	pr.OpenedAt = parseTime(openedAt)
	pr.MergedAt = parseTime(mergedAt)
	return pr, nil
}

func loadTicketPRs(ctx context.Context, q querier, ticketID string) ([]TicketPR, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+ticketPRColumns+` FROM ticket_prs WHERE ticket_id=? ORDER BY repo ASC, pr_number ASC`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var prs []TicketPR
	for rows.Next() {
		pr, err := scanTicketPR(rows)
		if err != nil {
			return nil, err
		}
		prs = append(prs, pr)
	}
	return prs, rows.Err()
}

func attachTicketPRs(ctx context.Context, q querier, found []Ticket) error {
	if len(found) == 0 {
		return nil
	}
	placeholders := make([]string, len(found))
	args := make([]any, len(found))
	byID := make(map[string]int, len(found))
	for i := range found {
		placeholders[i] = "?"
		args[i] = found[i].ID
		byID[found[i].ID] = i
	}
	rows, err := q.QueryContext(ctx,
		`SELECT `+ticketPRColumns+` FROM ticket_prs WHERE ticket_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY repo ASC, pr_number ASC`,
		args...,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		pr, err := scanTicketPR(rows)
		if err != nil {
			return err
		}
		if idx, ok := byID[pr.TicketID]; ok {
			found[idx].PRs = append(found[idx].PRs, pr)
		}
	}
	return rows.Err()
}

func upsertTicketPR(ctx context.Context, q querier, ticketID string, pr TicketPR, now time.Time) error {
	if pr.Repo == "" || pr.Number <= 0 {
		return nil
	}
	state := pr.State
	if state == "" {
		state = PROpen
	}
	var stateAt, openedAt, mergedAt any
	if pr.StateAt != nil {
		stateAt = stamp(*pr.StateAt)
	} else {
		stateAt = stamp(now)
	}
	if pr.OpenedAt != nil {
		openedAt = stamp(*pr.OpenedAt)
	} else {
		openedAt = stamp(now)
	}
	if pr.MergedAt != nil {
		mergedAt = stamp(*pr.MergedAt)
	}
	_, err := q.ExecContext(ctx, `
		INSERT INTO ticket_prs (
			ticket_id, repo, base_branch, pr_number, pr_state, pr_state_at, pr_opened_at,
			merged_at, merge_sha, shipping, merge_gate_decision, merge_gate_risk, merge_gate_reason, steward_retries
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(ticket_id, repo, pr_number) DO UPDATE SET
			base_branch = CASE WHEN excluded.base_branch != '' THEN excluded.base_branch ELSE ticket_prs.base_branch END,
			pr_state = excluded.pr_state,
			pr_state_at = excluded.pr_state_at,
			pr_opened_at = COALESCE(ticket_prs.pr_opened_at, excluded.pr_opened_at),
			merged_at = COALESCE(excluded.merged_at, ticket_prs.merged_at),
			merge_sha = CASE WHEN excluded.merge_sha != '' THEN excluded.merge_sha ELSE ticket_prs.merge_sha END,
			shipping = CASE WHEN excluded.shipping IS NOT NULL THEN excluded.shipping ELSE ticket_prs.shipping END,
			merge_gate_decision = CASE WHEN excluded.merge_gate_decision != '' THEN excluded.merge_gate_decision ELSE ticket_prs.merge_gate_decision END,
			merge_gate_risk = CASE WHEN excluded.merge_gate_risk != '' THEN excluded.merge_gate_risk ELSE ticket_prs.merge_gate_risk END,
			merge_gate_reason = CASE WHEN excluded.merge_gate_reason != '' THEN excluded.merge_gate_reason ELSE ticket_prs.merge_gate_reason END
	`, ticketID, pr.Repo, pr.BaseBranch, pr.Number, state, stateAt, openedAt, mergedAt, pr.MergeSHA, nullableString(pr.Shipping), pr.MergeGateDecision, pr.MergeGateRisk, pr.MergeGateReason, pr.StewardRetries)
	return err
}

// TicketPRs returns all pull requests recorded for a ticket.
func (s *Store) TicketPRs(ctx context.Context, ticketID string) ([]TicketPR, error) {
	return loadTicketPRs(ctx, s.q(), ticketID)
}

// OpenTicketPRs lists tickets that have at least one open pull request in
// ticket_prs (for multi-repo PR polling).
func (s *Store) OpenTicketPRs(ctx context.Context) ([]TicketPR, error) {
	rows, err := s.q().QueryContext(ctx, `
		SELECT p.ticket_id,p.repo,COALESCE(p.base_branch,''),p.pr_number,COALESCE(p.pr_state,''),p.pr_state_at,p.pr_opened_at,p.merged_at,COALESCE(p.merge_sha,''),COALESCE(p.shipping,''),COALESCE(p.merge_gate_decision,''),COALESCE(p.merge_gate_risk,''),COALESCE(p.merge_gate_reason,''),COALESCE(p.steward_retries,0)
		FROM ticket_prs p
		JOIN tickets t ON t.id = p.ticket_id
		WHERE t.state IN (?,?,?) AND COALESCE(p.pr_state,'') IN ('',?)
		ORDER BY t.created_at ASC, p.repo ASC, p.pr_number ASC`,
		StatePRReady, StateFailed, StateCancelled, PROpen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []TicketPR
	for rows.Next() {
		pr, err := scanTicketPR(rows)
		if err != nil {
			return nil, err
		}
		found = append(found, pr)
	}
	return found, rows.Err()
}

// SetTicketPRState updates one pull request row in ticket_prs and reconciles
// the parent ticket's aggregate state: when a pr_ready ticket has no remaining
// open PRs in ticket_prs, the ticket transitions to done (recording merged_at
// if at least one PR merged). Returns the updated ticket and whether it
// transitioned to a terminal state.
func (s *Store) SetTicketPRState(ctx context.Context, ticketID, repo string, number int, update PRUpdate) (Ticket, bool, error) {
	var updated Ticket
	var changed bool
	err := s.inTx(ctx, func(tx querier) error {
		ticket, err := s.loadTicketForUpdate(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		if !tracksOpenPR(ticket.State) {
			updated = ticket
			return nil
		}
		var merged any
		if update.State == PRMerged {
			merged = stamp(update.At)
		}
		var opened any
		if !update.OpenedAt.IsZero() {
			opened = stamp(update.OpenedAt)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE ticket_prs
			SET pr_state=?, pr_state_at=?, pr_opened_at=COALESCE(?, pr_opened_at), merged_at=COALESCE(?, merged_at),
				shipping=CASE WHEN ? != ? THEN NULL ELSE shipping END
			WHERE ticket_id=? AND repo=? AND pr_number=?`,
			update.State, stamp(update.At), opened, merged, update.State, PROpen, ticketID, repo, number)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			updated = ticket
			return nil
		}

		// Reconcile parent ticket aggregate state across all its PRs.
		var openCount, mergedCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT
				SUM(CASE WHEN COALESCE(pr_state,'') IN ('',?) THEN 1 ELSE 0 END),
				SUM(CASE WHEN pr_state=? THEN 1 ELSE 0 END)
			FROM ticket_prs WHERE ticket_id=?`, PROpen, PRMerged, ticketID).Scan(&openCount, &mergedCount); err != nil {
			return err
		}

		now := s.now()
		if openCount == 0 && (ticket.State == StatePRReady || (ticket.State == StateFailed && mergedCount > 0)) {
			nextPRState := PRClosed
			var ticketMerged any
			if mergedCount > 0 {
				nextPRState = PRMerged
				ticketMerged = stamp(update.At)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tickets
				SET state=?, pr_state=?, pr_state_at=?, merged_at=COALESCE(merged_at, ?), shipping=NULL, updated_at=?
				WHERE id=?`,
				StateDone, nextPRState, stamp(update.At), ticketMerged, stamp(now), ticketID); err != nil {
				return err
			}
			if err := deleteTicketCheckpoints(ctx, tx, ticketID, ""); err != nil {
				return err
			}
			if mergedCount > 0 && ticket.State != StateCancelled && len(update.Triggers) > 0 {
				if err := insertPendingTriggers(ctx, tx, update.Triggers, now); err != nil {
					return err
				}
			}
			changed = true
		} else if update.State != PROpen {
			if _, err := tx.ExecContext(ctx, `UPDATE tickets SET updated_at=? WHERE id=?`, stamp(now), ticketID); err != nil {
				return err
			}
			changed = true
		}

		updated, err = loadTicket(ctx, tx, ticketID)
		return err
	})
	if err != nil {
		return Ticket{}, false, err
	}
	return updated, changed, nil
}
