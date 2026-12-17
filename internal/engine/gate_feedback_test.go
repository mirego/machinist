package engine

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/runner"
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

func feedbacks(rounds []protocol.GateFeedbackRound) string {
	parts := make([]string, len(rounds))
	for index, round := range rounds {
		parts[index] = round.Feedback
	}
	return strings.Join(parts, " | ")
}

func TestWithGateFeedbackKeepsEveryRoundOnce(t *testing.T) {
	at := time.Date(2026, 12, 16, 13, 5, 0, 0, time.UTC)
	requested := func(round, minute int, feedback string) *tickets.Gate {
		decided := at.Add(time.Duration(minute) * time.Minute)
		return &tickets.Gate{Decision: tickets.GateDecisionChangesRequested, DecidedBy: "alice", DecidedAt: &decided, Reason: feedback, Revisions: round}
	}
	// The checkpoint saved when the job paused at the gate.
	paused := &protocol.Checkpoint{FailedStep: "approve", ControlFiles: map[string]string{"review.md": "# Review"}}

	first := withGateFeedback(paused, requested(1, 1, "Item 2: note only & <keep> item 3."), "approve")
	if _, ok := paused.ControlFiles[protocol.GateFeedbackFile]; ok {
		t.Fatal("the stored checkpoint was modified")
	}
	if first.ControlFiles["review.md"] != "# Review" || first.FailedStep != "approve" {
		t.Fatalf("the rest of the checkpoint changed: %+v", first)
	}
	if raw := first.ControlFiles[protocol.GateFeedbackFile]; !strings.Contains(raw, "note only & <keep> item 3.") {
		t.Fatalf("feedback was escaped:\n%s", raw)
	}
	got := gateFeedbackIn(t, first)
	if got.Version != 1 || got.Gate != "approve" || len(got.Rounds) != 1 {
		t.Fatalf("first round = %+v", got)
	}
	if round := got.Rounds[0]; round.Round != 1 || round.By != "alice" || !round.At.Equal(at.Add(time.Minute)) {
		t.Fatalf("round 1 = %+v", round)
	}

	// The job paused at the gate again; that checkpoint carries round 1.
	pausedAgain := &protocol.Checkpoint{FailedStep: "approve", ControlFiles: map[string]string{protocol.GateFeedbackFile: first.ControlFiles[protocol.GateFeedbackFile]}}
	second := withGateFeedback(pausedAgain, requested(2, 2, "Item 3 is tracked in #2238."), "approve")
	if got := gateFeedbackIn(t, second); len(got.Rounds) != 2 || got.Rounds[1].Round != 2 || feedbacks(got.Rounds) != "Item 2: note only & <keep> item 3. | Item 3 is tracked in #2238." {
		t.Fatalf("second round = %+v", got.Rounds)
	}

	// The claim is retried after a runner died: same checkpoint, same file.
	if again := withGateFeedback(pausedAgain, requested(2, 2, "Item 3 is tracked in #2238."), "approve"); again.ControlFiles[protocol.GateFeedbackFile] != second.ControlFiles[protocol.GateFeedbackFile] {
		t.Fatal("a retried claim built a different file")
	}

	// A step of round 2 failed and is retried: its checkpoint names the failed
	// step and already carries round 2, which is not added twice.
	failed := &protocol.Checkpoint{FailedStep: "render", ControlFiles: map[string]string{protocol.GateFeedbackFile: second.ControlFiles[protocol.GateFeedbackFile]}}
	if got := gateFeedbackIn(t, withGateFeedback(failed, requested(2, 2, "Item 3 is tracked in #2238."), "approve")); got.Gate != "approve" || len(got.Rounds) != 2 {
		t.Fatalf("retried step = %+v, want the 2 rounds once", got)
	}

	// After an approval, a retry before the gate starts its count again; the
	// earlier rounds stay in the file.
	restarted := withGateFeedback(failed, requested(1, 9, "Fix the date."), "approve")
	if got := gateFeedbackIn(t, restarted); feedbacks(got.Rounds) != "Item 2: note only & <keep> item 3. | Item 3 is tracked in #2238. | Fix the date." {
		t.Fatalf("restarted count = %+v", got.Rounds)
	}

	// A file from another gate is not carried into this one.
	if got := gateFeedbackIn(t, withGateFeedback(second, requested(1, 3, "Shorter title."), "publish")); got.Gate != "publish" || feedbacks(got.Rounds) != "Shorter title." {
		t.Fatalf("other gate = %+v", got)
	}

	// Approved, denied or plain resumed runs get the checkpoint as stored.
	for _, gate := range []*tickets.Gate{nil, {Decision: tickets.GateDecisionApproved, Revisions: 2}, {Decision: tickets.GateDecisionChangesRequested}} {
		if out := withGateFeedback(paused, gate, "approve"); out != paused {
			t.Fatalf("withGateFeedback(%+v) changed the checkpoint", gate)
		}
	}
	if out := withGateFeedback(paused, requested(1, 1, "x"), ""); out != paused {
		t.Fatal("a run with no gate to revise changed the checkpoint")
	}
	if withGateFeedback(nil, requested(1, 1, "x"), "approve") != nil {
		t.Fatal("a missing checkpoint must stay missing")
	}
}

func TestWithGateFeedbackStaysWithinAControlFile(t *testing.T) {
	at := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	checkpoint := &protocol.Checkpoint{FailedStep: "approve"}
	for round := 1; round <= 20; round++ {
		decided := at.Add(time.Duration(round) * time.Minute)
		gate := &tickets.Gate{Decision: tickets.GateDecisionChangesRequested, DecidedBy: "alice", DecidedAt: &decided, Reason: strings.Repeat("x", 4000), Revisions: round}
		checkpoint = withGateFeedback(checkpoint, gate, "approve")
	}
	raw := checkpoint.ControlFiles[protocol.GateFeedbackFile]
	if len(raw) > protocol.MaxControlFileBytes {
		t.Fatalf("file is %d bytes, over the %d the runner keeps", len(raw), protocol.MaxControlFileBytes)
	}
	got := gateFeedbackIn(t, checkpoint)
	if last := got.Rounds[len(got.Rounds)-1]; last.Round != 20 || len(got.Rounds) < 10 {
		t.Fatalf("kept rounds %d..%d, want the newest ones", got.Rounds[0].Round, last.Round)
	}
}

func TestRevisedGateIsTheFirstGateAfterTheStep(t *testing.T) {
	steps := []runner.Step{
		{Name: "collect", Run: "true"},
		{Name: "qualify", Run: "true"},
		{Name: "render", Run: "true"},
		{Name: "approve", Gate: &runner.Gate{Message: "Ok?", Revise: "qualify"}},
		{Name: "post", Run: "true"},
		{Name: "publish", Gate: &runner.Gate{Message: "Publish?"}},
		{Name: "done", Run: "true"},
	}
	for step, want := range map[string]string{"qualify": "approve", "render": "approve", "post": "publish", "done": "", "missing": ""} {
		if got := revisedGate(steps, step); got != want {
			t.Fatalf("revisedGate(%q) = %q, want %q", step, got, want)
		}
	}
}
