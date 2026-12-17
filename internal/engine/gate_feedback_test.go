package engine

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/tickets"
)

func gateFeedbackIn(t *testing.T, checkpoint *protocol.Checkpoint) protocol.GateFeedback {
	t.Helper()
	raw, ok := checkpoint.ControlFiles[protocol.GateFeedbackFile]
	if !ok {
		t.Fatalf("checkpoint has no %s: %v", protocol.GateFeedbackFile, checkpoint.ControlFiles)
	}
	var feedback protocol.GateFeedback
	if err := json.Unmarshal([]byte(raw), &feedback); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", protocol.GateFeedbackFile, err, raw)
	}
	return feedback
}

func TestWithGateFeedbackAddsEachRoundOnce(t *testing.T) {
	at := time.Date(2026, 12, 16, 13, 5, 0, 0, time.UTC)
	stored := &protocol.Checkpoint{FailedStep: "approve", ControlFiles: map[string]string{"review.md": "# Review"}}
	requested := func(round int, feedback string) *tickets.Gate {
		decided := at.Add(time.Duration(round) * time.Minute)
		return &tickets.Gate{Decision: tickets.GateDecisionChangesRequested, DecidedBy: "alice", DecidedAt: &decided, Reason: feedback, Revisions: round}
	}

	first := withGateFeedback(stored, requested(1, "Item 2: note only."))
	if _, ok := stored.ControlFiles[protocol.GateFeedbackFile]; ok {
		t.Fatal("the stored checkpoint was modified")
	}
	if first.ControlFiles["review.md"] != "# Review" || first.FailedStep != "approve" {
		t.Fatalf("the rest of the checkpoint changed: %+v", first)
	}
	got := gateFeedbackIn(t, first)
	if got.Version != 1 || got.Gate != "approve" || len(got.Rounds) != 1 {
		t.Fatalf("first round = %+v", got)
	}
	if round := got.Rounds[0]; round.Round != 1 || round.By != "alice" || round.Feedback != "Item 2: note only." || !round.At.Equal(at.Add(time.Minute)) {
		t.Fatalf("round 1 = %+v", round)
	}

	// The job paused at the gate again: that checkpoint carries round 1.
	paused := &protocol.Checkpoint{FailedStep: "approve", ControlFiles: map[string]string{protocol.GateFeedbackFile: first.ControlFiles[protocol.GateFeedbackFile]}}
	second := withGateFeedback(paused, requested(2, "Item 3 is tracked in #2238."))
	if got := gateFeedbackIn(t, second); len(got.Rounds) != 2 || got.Rounds[0].Feedback != "Item 2: note only." || got.Rounds[1].Round != 2 || got.Rounds[1].Feedback != "Item 3 is tracked in #2238." {
		t.Fatalf("second round = %+v", got.Rounds)
	}

	// Building the same round again (a claim retried after a runner died, or a
	// file that already has it) does not repeat it.
	again := withGateFeedback(second, requested(2, "Item 3 is tracked in #2238."))
	if got := gateFeedbackIn(t, again); len(got.Rounds) != 2 {
		t.Fatalf("rebuilt round 2 = %+v, want 2 rounds", got.Rounds)
	}

	// A file from another gate is not carried into this one.
	other := &protocol.Checkpoint{FailedStep: "publish", ControlFiles: map[string]string{protocol.GateFeedbackFile: first.ControlFiles[protocol.GateFeedbackFile]}}
	if got := gateFeedbackIn(t, withGateFeedback(other, requested(1, "Shorter title."))); got.Gate != "publish" || len(got.Rounds) != 1 || got.Rounds[0].Feedback != "Shorter title." {
		t.Fatalf("other gate = %+v", got)
	}

	// Approved, denied or plain resumed runs get the checkpoint as stored.
	for _, gate := range []*tickets.Gate{nil, {Decision: tickets.GateDecisionApproved, Revisions: 2}, {Decision: tickets.GateDecisionChangesRequested}} {
		if out := withGateFeedback(stored, gate); out != stored {
			t.Fatalf("withGateFeedback(%+v) changed the checkpoint", gate)
		}
	}
	if withGateFeedback(nil, requested(1, "x")) != nil {
		t.Fatal("a missing checkpoint must stay missing")
	}
}
