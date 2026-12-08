package tickets

import (
	"testing"
	"time"
)

func TestTicketPRsReconcileAggregateState(t *testing.T) {
	store := openStore(t)
	ctx := t.Context()

	ticket := createTicket(t, store, "multi-pr:test:1")
	now := time.Now().UTC().Truncate(time.Second)

	updated, ok, err := store.Apply(ctx, ticket.ID, StateWorking, Transition{
		State: StatePRReady,
		PRs: []TicketPR{
			{Repo: "owner/api", Number: 10, State: PROpen, StateAt: &now, OpenedAt: &now},
			{Repo: "owner/web", Number: 20, State: PROpen, StateAt: &now, OpenedAt: &now},
		},
	})
	if err != nil || !ok {
		t.Fatalf("Apply failed: ok=%v err=%v", ok, err)
	}
	if len(updated.PRs) != 2 {
		t.Fatalf("PRs len = %d, want 2", len(updated.PRs))
	}

	// Merging the first PR keeps the ticket in pr_ready while the second is still open.
	afterFirst, changed, err := store.SetTicketPRState(ctx, ticket.ID, "owner/api", 10, PRUpdate{
		Number: 10,
		State:  PRMerged,
		At:     now.Add(time.Minute),
	})
	if err != nil || !changed {
		t.Fatalf("SetTicketPRState(first) changed=%v err=%v", changed, err)
	}
	if afterFirst.State != StatePRReady {
		t.Fatalf("state after first merge = %q, want %q", afterFirst.State, StatePRReady)
	}

	// Merging the second PR moves the ticket to done.
	afterSecond, changed, err := store.SetTicketPRState(ctx, ticket.ID, "owner/web", 20, PRUpdate{
		Number: 20,
		State:  PRMerged,
		At:     now.Add(2 * time.Minute),
	})
	if err != nil || !changed {
		t.Fatalf("SetTicketPRState(second) changed=%v err=%v", changed, err)
	}
	if afterSecond.State != StateDone {
		t.Fatalf("state after second merge = %q, want %q", afterSecond.State, StateDone)
	}
	if afterSecond.PRState != PRMerged || afterSecond.MergedAt == nil {
		t.Fatalf("expected merged state and merged_at, got pr_state=%q merged_at=%v", afterSecond.PRState, afterSecond.MergedAt)
	}

	// ListTicketsPage also attaches PRs.
	page, err := store.ListTicketsPage(ctx, TicketFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Tickets) != 1 || len(page.Tickets[0].PRs) != 2 {
		t.Fatalf("ListTicketsPage PRs = %+v", page.Tickets)
	}
}
