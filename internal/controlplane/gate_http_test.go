package controlplane

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/owainlewis/machinist/internal/config"
	"github.com/owainlewis/machinist/internal/factory"
	"github.com/owainlewis/machinist/internal/fakegh"
	"github.com/owainlewis/machinist/internal/protocol"
	"github.com/owainlewis/machinist/internal/runner"
	"github.com/owainlewis/machinist/internal/tickets"
)

func gatedFactory() *factory.Factory {
	return &factory.Factory{
		Presets: map[string]factory.Preset{
			"default": {
				Name: "default",
				Steps: []runner.Step{
					{Name: "checkout", Run: "true"},
					{Name: "spec", Run: "true"},
					{Name: "approve-spec", Gate: &runner.Gate{Message: "Build this spec?", Details: "spec.md", TimeoutMillis: int64((24 * time.Hour).Milliseconds())}},
					{Name: "implement", Run: "true"},
					{Name: "publish", Run: "true"},
				},
			},
		},
		Files: map[string]string{},
	}
}

// pauseJobAtGate creates a job, runs it, and completes the run at the gate step
// with a saved checkpoint and gate details so the ticket enters StateWaiting.
func pauseJobAtGate(t *testing.T, f *fixture, key, details string) tickets.Ticket {
	t.Helper()
	created := f.run(t, key)
	if _, err := f.store.QueueRun(t.Context(), created.ID, protocol.StepsHarness); err != nil {
		t.Fatal(err)
	}
	runReq, err := f.server.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
	if err != nil || runReq == nil || runReq.TicketID != created.ID {
		t.Fatalf("assign = %+v (want ticket %s), err = %v", runReq, created.ID, err)
	}
	completion := protocol.Completion{
		State:       tickets.RunWaiting,
		GateStep:    "approve-spec",
		GateDetails: details,
		Checkpoint: &protocol.Checkpoint{
			FailedStep:   "approve-spec",
			HeadSHA:      "1111111",
			BaseRef:      "origin/main",
			BaseSHA:      "0000000",
			Patch:        []byte("spec-patch"),
			ControlFiles: map[string]string{"spec.md": details},
		},
		Stages: []protocol.StageResult{
			{Name: "checkout", Kind: "step", State: "succeeded"},
			{Name: "spec", Kind: "step", State: "succeeded"},
			{Name: "approve-spec", Kind: "gate", State: protocol.StageWaiting},
			{Name: "implement", Kind: "step", State: protocol.StageSkipped},
			{Name: "publish", Kind: "step", State: protocol.StageSkipped},
		},
	}
	if resp, body := f.call(t, http.MethodPost, "/api/v1/runs/"+runReq.RunID+"/complete", f.token, completion); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("complete waiting status = %d: %s", resp.StatusCode, body)
	}
	tk, err := f.store.Ticket(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State != tickets.StateWaiting {
		t.Fatalf("ticket state = %q, want waiting", tk.State)
	}
	return tk
}

func (f *fixture) callRaw(t *testing.T, method, path, token, contentType string, body []byte) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, f.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := f.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

type auditRecord struct {
	Audit     bool   `json:"audit"`
	Action    string `json:"action"`
	ActorID   string `json:"actor_id"`
	ActorName string `json:"actor_name"`
	Target    string `json:"target"`
	Outcome   string `json:"outcome"`
}

func parseAuditRecords(t *testing.T, raw string) []auditRecord {
	t.Helper()
	var out []auditRecord
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] != '{' {
			continue
		}
		var rec auditRecord
		if err := json.Unmarshal([]byte(line), &rec); err == nil && rec.Audit {
			out = append(out, rec)
		}
	}
	return out
}

func hasAudit(records []auditRecord, action, target, actorName string) bool {
	for _, rec := range records {
		if rec.Action == action && rec.Target == target && rec.Outcome == "succeeded" && (actorName == "" || rec.ActorName == actorName) {
			return true
		}
	}
	return false
}

func TestGateApproveAndDenyHTTP(t *testing.T) {
	f := newFixture(t)
	var auditBuf bytes.Buffer
	f.server.auditLog = newAuditLogger(&auditBuf)
	loaded := gatedFactory()
	f.server.factory = loaded
	f.server.engine.Factory = loaded

	// Non-waiting job omits gate in /machinist/jobs/{id} and /machinist/jobs, and returns 409 on approve/deny.
	plain := f.run(t, "plain-job")
	resp, body := f.call(t, http.MethodGet, "/machinist/jobs/"+plain.ID, f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get plain job = %d: %s", resp.StatusCode, body)
	}
	var rawJob map[string]any
	if err := json.Unmarshal(body, &rawJob); err != nil {
		t.Fatal(err)
	}
	if _, hasGate := rawJob["gate"]; hasGate {
		t.Fatalf("expected non-gated job to omit gate field, got %s", body)
	}
	for _, path := range []string{
		"/api/v1/tickets/" + plain.ID + "/approve",
		"/api/v1/tickets/" + plain.ID + "/deny",
		"/machinist/jobs/" + plain.ID + "/approve",
		"/machinist/jobs/" + plain.ID + "/deny",
	} {
		resp, body := f.callRaw(t, http.MethodPost, path, f.token, "", nil)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("%s on working job = %d: %s, want 409", path, resp.StatusCode, body)
		}
	}
	for _, path := range []string{
		"/api/v1/tickets/t_missing/approve",
		"/api/v1/tickets/t_missing/deny",
		"/machinist/jobs/t_missing/approve",
		"/machinist/jobs/t_missing/deny",
	} {
		resp, body := f.callRaw(t, http.MethodPost, path, f.token, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s on missing job = %d: %s, want 404", path, resp.StatusCode, body)
		}
	}

	// Pause job1 at gate and inspect GET responses.
	waiting1 := pauseJobAtGate(t, f, "gate-job-1", "# Spec\nBuild feature X")

	// GET /machinist/jobs/{id} exposes state=waiting and gate fields.
	resp, body = f.call(t, http.MethodGet, "/machinist/jobs/"+waiting1.ID, f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get waiting job = %d: %s", resp.StatusCode, body)
	}
	gotJob := decodeJob(t, body)
	if gotJob.State != JobWaiting || gotJob.Gate == nil {
		t.Fatalf("waiting job = %+v", gotJob)
	}
	if gotJob.Gate.Step != "approve-spec" || gotJob.Gate.Message != "Build this spec?" || gotJob.Gate.Details != "# Spec\nBuild feature X" || gotJob.Gate.WaitingSince == nil || gotJob.Gate.TimeoutAt == nil {
		t.Fatalf("waiting job gate = %+v", gotJob.Gate)
	}

	// GET /machinist/jobs includes state=waiting + gate for waiting job, and omits gate for non-gated job.
	resp, body = f.call(t, http.MethodGet, "/machinist/jobs", f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list jobs = %d: %s", resp.StatusCode, body)
	}
	var jobList struct {
		Jobs []job `json:"jobs"`
	}
	if err := json.Unmarshal(body, &jobList); err != nil {
		t.Fatal(err)
	}
	foundWaiting := false
	for _, item := range jobList.Jobs {
		if item.ID == waiting1.ID {
			foundWaiting = true
			if item.State != JobWaiting || item.Gate == nil || item.Gate.Step != "approve-spec" || item.Gate.Message != "Build this spec?" {
				t.Fatalf("list job waiting item = %+v", item)
			}
		}
		if item.ID == plain.ID && item.Gate != nil {
			t.Fatalf("list job plain item unexpectedly has gate: %+v", item.Gate)
		}
	}
	if !foundWaiting {
		t.Fatalf("waiting job %s not found in GET /machinist/jobs", waiting1.ID)
	}

	// GET /api/v1/tickets/{id} includes gate object on ticket.
	resp, body = f.call(t, http.MethodGet, "/api/v1/tickets/"+waiting1.ID, f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get waiting ticket = %d: %s", resp.StatusCode, body)
	}
	var ticketDetail struct {
		Ticket      tickets.Ticket   `json:"ticket"`
		GateDetails *gateDetailsView `json:"gate_details"`
	}
	if err := json.Unmarshal(body, &ticketDetail); err != nil {
		t.Fatal(err)
	}
	if ticketDetail.Ticket.State != tickets.StateWaiting || ticketDetail.Ticket.Gate == nil || ticketDetail.Ticket.Gate.Step != "approve-spec" || ticketDetail.Ticket.Gate.Message != "Build this spec?" || ticketDetail.Ticket.Gate.Details != "# Spec\nBuild feature X" {
		t.Fatalf("ticket detail = %+v", ticketDetail.Ticket)
	}
	// The job page gets the details rendered; the raw text stays on the ticket.
	if ticketDetail.GateDetails == nil || ticketDetail.GateDetails.Intro != "<h1>Spec</h1>\n<p>Build feature X</p>\n" {
		t.Fatalf("gate details = %+v", ticketDetail.GateDetails)
	}

	// Malformed JSON returns 400.
	resp, body = f.callRaw(t, http.MethodPost, "/api/v1/tickets/"+waiting1.ID+"/approve", f.token, "application/json", []byte("{bad"))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed json = %d: %s, want 400", resp.StatusCode, body)
	}

	// Approve waiting1 via /api/v1/tickets/{id}/approve WITH trimmed+capped >1KiB UTF-8 reason.
	longReason := "  " + strings.Repeat("a", 1023) + "é overflow  "
	resp, body = f.call(t, http.MethodPost, "/api/v1/tickets/"+waiting1.ID+"/approve", f.token, map[string]string{"reason": longReason})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve ticket = %d: %s", resp.StatusCode, body)
	}
	approvedTk := decodeTicket(t, body)
	if approvedTk.State != tickets.StateWorking || approvedTk.Gate == nil || approvedTk.Gate.Decision != tickets.GateDecisionApproved || approvedTk.Gate.DecidedBy != "runner-1" || approvedTk.Gate.DecidedAt == nil {
		t.Fatalf("approved ticket = %+v", approvedTk)
	}
	if !utf8.ValidString(approvedTk.Gate.Reason) || len(approvedTk.Gate.Reason) > maxGateReasonBytes || approvedTk.Gate.Reason != strings.Repeat("a", 1023) {
		t.Fatalf("capped reason = %q (len=%d, valid=%v)", approvedTk.Gate.Reason, len(approvedTk.Gate.Reason), utf8.ValidString(approvedTk.Gate.Reason))
	}
	if approvedTk.Gate.Step != "" || approvedTk.Gate.Message != "" || approvedTk.Gate.Details != "" || approvedTk.Gate.WaitingSince != nil {
		t.Fatalf("expected active wait fields cleared after approve: %+v", approvedTk.Gate)
	}

	// Decision metadata is visible in GET /api/v1/tickets/{id} and GET /machinist/jobs/{id}.
	resp, body = f.call(t, http.MethodGet, "/machinist/jobs/"+waiting1.ID, f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get approved job = %d: %s", resp.StatusCode, body)
	}
	approvedJob := decodeJob(t, body)
	if approvedJob.State != JobQueued || approvedJob.Gate == nil || approvedJob.Gate.Decision != tickets.GateDecisionApproved || approvedJob.Gate.DecidedBy != "runner-1" || approvedJob.Gate.DecidedAt == nil {
		t.Fatalf("approved job view = %+v", approvedJob)
	}

	// Resumed run picks up from "implement" with the saved checkpoint.
	if _, err := f.store.QueueRun(t.Context(), waiting1.ID, protocol.StepsHarness); err != nil {
		t.Fatal(err)
	}
	resumed, err := f.server.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
	if err != nil || resumed == nil {
		t.Fatalf("resumed assign = %+v, err = %v", resumed, err)
	}
	if resumed.TicketID != waiting1.ID || resumed.ResumeFromStep != "implement" || resumed.Checkpoint == nil || string(resumed.Checkpoint.Patch) != "spec-patch" {
		t.Fatalf("resumed run = %+v", resumed)
	}

	// Second approve on already-approved ticket returns 409 Conflict.
	if resp, body := f.callRaw(t, http.MethodPost, "/api/v1/tickets/"+waiting1.ID+"/approve", f.token, "", nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("double approve = %d: %s, want 409", resp.StatusCode, body)
	}

	// Approve waiting2 via /machinist/jobs/{id}/approve with EMPTY body.
	waiting2 := pauseJobAtGate(t, f, "gate-job-2", "spec 2")
	resp, body = f.callRaw(t, http.MethodPost, "/machinist/jobs/"+waiting2.ID+"/approve", f.token, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve job empty body = %d: %s", resp.StatusCode, body)
	}
	approvedJob2 := decodeJob(t, body)
	if approvedJob2.State != JobQueued || approvedJob2.Gate == nil || approvedJob2.Gate.Decision != tickets.GateDecisionApproved || approvedJob2.Gate.Reason != "" {
		t.Fatalf("approved job2 = %+v", approvedJob2)
	}

	// Deny waiting3 via /api/v1/tickets/{id}/deny WITH reason.
	waiting3 := pauseJobAtGate(t, f, "gate-job-3", "spec 3")
	resp, body = f.call(t, http.MethodPost, "/api/v1/tickets/"+waiting3.ID+"/deny", f.token, map[string]string{"reason": "  needs rework  "})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deny ticket = %d: %s", resp.StatusCode, body)
	}
	deniedTk := decodeTicket(t, body)
	if deniedTk.State != tickets.StateCancelled || deniedTk.Gate == nil || deniedTk.Gate.Decision != tickets.GateDecisionDenied || deniedTk.Gate.DecidedBy != "runner-1" || deniedTk.Gate.Reason != "needs rework" {
		t.Fatalf("denied ticket = %+v", deniedTk)
	}

	// Deny waiting4 via /machinist/jobs/{id}/deny with EMPTY body.
	waiting4 := pauseJobAtGate(t, f, "gate-job-4", "spec 4")
	resp, body = f.callRaw(t, http.MethodPost, "/machinist/jobs/"+waiting4.ID+"/deny", f.token, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deny job empty body = %d: %s", resp.StatusCode, body)
	}
	deniedJob4 := decodeJob(t, body)
	if deniedJob4.State != JobCancelled || deniedJob4.Gate == nil || deniedJob4.Gate.Decision != tickets.GateDecisionDenied || deniedJob4.Gate.Reason != "" {
		t.Fatalf("denied job4 = %+v", deniedJob4)
	}

	// Check GET /api/v1/tickets/{id} preserves denied decision metadata.
	resp, body = f.call(t, http.MethodGet, "/api/v1/tickets/"+waiting3.ID, f.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get denied ticket = %d: %s", resp.StatusCode, body)
	}
	var deniedDetail struct {
		Ticket      tickets.Ticket   `json:"ticket"`
		GateDetails *gateDetailsView `json:"gate_details"`
	}
	if err := json.Unmarshal(body, &deniedDetail); err != nil {
		t.Fatal(err)
	}
	if deniedDetail.Ticket.Gate == nil || deniedDetail.Ticket.Gate.Decision != tickets.GateDecisionDenied || deniedDetail.Ticket.Gate.Reason != "needs rework" || deniedDetail.GateDetails != nil {
		t.Fatalf("denied detail = %+v", deniedDetail.Ticket)
	}

	// Verify audit log entries for all four decisions.
	records := parseAuditRecords(t, auditBuf.String())
	for _, want := range []struct {
		action string
		target string
	}{
		{"gate.approved", waiting1.ID},
		{"gate.approved", waiting2.ID},
		{"gate.denied", waiting3.ID},
		{"gate.denied", waiting4.ID},
	} {
		if !hasAudit(records, want.action, want.target, "runner-1") {
			t.Fatalf("missing audit record %+v in %+v", want, records)
		}
	}
}

func TestGateRBACAndTokens(t *testing.T) {
	of := newOAuthFixture(t, "github:boss")
	loaded := gatedFactory()
	of.server.factory = loaded
	of.server.engine.Factory = loaded
	if err := of.store.AddProject(t.Context(), "owner/repo", "boss"); err != nil {
		t.Fatal(err)
	}

	of.gh.setIdentity(1, "boss", "Boss", "https://avatars.githubusercontent.com/u/1", []map[string]any{{"email": "boss@team.example", "primary": true, "verified": true}})
	_, adminCookie := of.doOAuthLogin(t, "/", nil)
	_, memberCookie := of.createUserWithSession(t, 2, "dev", "dev@team.example", tickets.UserRoleMember)
	_, viewerCookie := of.createUserWithSession(t, 3, "obs", "obs@team.example", tickets.UserRoleViewer)

	readTok, err := of.store.CreateScopedToken(t.Context(), "ci-read", tickets.RoleOperator, tickets.ScopeRead)
	if err != nil {
		t.Fatal(err)
	}
	runTok, err := of.store.CreateScopedToken(t.Context(), "ci-run", tickets.RoleOperator, tickets.ScopeRun)
	if err != nil {
		t.Fatal(err)
	}
	runnerTok, err := of.store.CreateToken(t.Context(), "vm-runner", tickets.RoleRunner)
	if err != nil {
		t.Fatal(err)
	}

	makeWaiting := func(key string) string {
		t.Helper()
		rec := of.doReq(http.MethodPost, "/machinist/run", nil, runTok, map[string]any{
			"key":    key,
			"preset": "default",
			"vars":   map[string]string{"repo": "owner/repo"},
			"prompt": "Gate RBAC test",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("run %s = %d: %s", key, rec.Code, rec.Body.String())
		}
		var created job
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if _, err := of.store.QueueRun(t.Context(), created.ID, protocol.StepsHarness); err != nil {
			t.Fatal(err)
		}
		runReq, err := of.server.engine.Assign(t.Context(), "vm-runner", []string{protocol.StepsHarness}, nil, false)
		if err != nil || runReq == nil || runReq.TicketID != created.ID {
			t.Fatalf("assign = %+v (want ticket %s), err = %v", runReq, created.ID, err)
		}
		if err := of.server.engine.Complete(t.Context(), runReq.RunID, protocol.Completion{
			State:       tickets.RunWaiting,
			GateStep:    "approve-spec",
			GateDetails: "spec",
			Checkpoint:  &protocol.Checkpoint{FailedStep: "approve-spec", HeadSHA: "111", Patch: []byte("p")},
		}); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}

	// Forbidden callers get 403 (and unauthenticated gets 401) across all 4 endpoints.
	id := makeWaiting("rbac-forbidden")
	for _, path := range []string{
		"/api/v1/tickets/" + id + "/approve",
		"/api/v1/tickets/" + id + "/deny",
		"/machinist/jobs/" + id + "/approve",
		"/machinist/jobs/" + id + "/deny",
	} {
		if code := of.doReq(http.MethodPost, path, nil, "", nil).Code; code != http.StatusUnauthorized {
			t.Fatalf("unauth %s = %d, want 401", path, code)
		}
		if code := of.doReq(http.MethodPost, path, viewerCookie, "", nil).Code; code != http.StatusForbidden {
			t.Fatalf("viewer %s = %d, want 403", path, code)
		}
		if code := of.doReq(http.MethodPost, path, nil, readTok, nil).Code; code != http.StatusForbidden {
			t.Fatalf("read token %s = %d, want 403", path, code)
		}
		if code := of.doReq(http.MethodPost, path, nil, runnerTok, nil).Code; code != http.StatusForbidden {
			t.Fatalf("runner token %s = %d, want 403", path, code)
		}
	}

	// Authorized callers (member, admin, run token) get 200 on both approve and deny paths.
	cases := []struct {
		name       string
		pathSuffix string
		cookie     *http.Cookie
		bearer     string
		wantAction string
		wantActor  string
	}{
		{"member approves via tickets", "/api/v1/tickets/%s/approve", memberCookie, "", "gate.approved", "dev"},
		{"admin denies via tickets", "/api/v1/tickets/%s/deny", adminCookie, "", "gate.denied", "boss"},
		{"run token approves via jobs", "/machinist/jobs/%s/approve", nil, runTok, "gate.approved", "ci-run"},
		{"member denies via jobs", "/machinist/jobs/%s/deny", memberCookie, "", "gate.denied", "dev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobID := makeWaiting("rbac-" + tc.name)
			path := strings.Replace(tc.pathSuffix, "%s", jobID, 1)
			rec := of.doReq(http.MethodPost, path, tc.cookie, tc.bearer, map[string]string{"reason": "ok"})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d: %s, want 200", tc.name, rec.Code, rec.Body.String())
			}
			records := parseAuditRecords(t, of.logs.String())
			if !hasAudit(records, tc.wantAction, jobID, tc.wantActor) {
				t.Fatalf("missing audit %s for %s by %s in %+v", tc.wantAction, jobID, tc.wantActor, records)
			}
		})
	}
}

func TestGateApproveAfterReloadChanges(t *testing.T) {
	fakegh.Install(t, "machinist-bot")
	dir := t.TempDir()
	factoryDir := filepath.Join(dir, "factory")
	presetsDir := filepath.Join(factoryDir, "presets")
	if err := os.MkdirAll(presetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePreset := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(presetsDir, name+".yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePreset("default", "description: Default\nsteps:\n  - name: work\n    run: true\n")
	writePreset("feature", `description: Feature with gate
steps:
  - name: checkout
    run: true
  - name: spec
    run: true
  - name: approve-spec
    gate:
      message: Build this spec?
      timeout: 24h
  - name: implement
    run: true
`)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := "server:\n  listen: 127.0.0.1:0\n  factory: " + factoryDir + "\n  default_preset: default\ngithub:\n  handle: machinist-bot\n  repositories:\n    - owner/repo\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := factory.Load(factoryDir)
	if err != nil {
		t.Fatal(err)
	}
	store := openTestStore(t)
	var auditBuf bytes.Buffer
	srv, err := New(cfg, store, loaded, "v1.2.3", &auditBuf)
	if err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateToken(t.Context(), "admin", tickets.RoleAll)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(srv.Handler())
	t.Cleanup(web.Close)
	f := &fixture{server: srv, store: store, http: web, token: token}

	pauseFeature := func(key string) tickets.Ticket {
		t.Helper()
		resp, body := f.call(t, http.MethodPost, "/machinist/run", f.token, map[string]any{
			"key":    key,
			"preset": "feature",
			"vars":   map[string]string{"repo": "owner/repo"},
			"prompt": "Build it",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("run %s = %d: %s", key, resp.StatusCode, body)
		}
		created := decodeJob(t, body)
		if err := srv.engine.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		runReq, err := srv.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
		if err != nil || runReq == nil {
			t.Fatalf("assign = %+v, err = %v", runReq, err)
		}
		if err := srv.engine.Complete(t.Context(), runReq.RunID, protocol.Completion{
			State:       tickets.RunWaiting,
			GateStep:    "approve-spec",
			GateDetails: "spec text",
			Checkpoint:  &protocol.Checkpoint{FailedStep: "approve-spec", HeadSHA: "abc", Patch: []byte("p")},
		}); err != nil {
			t.Fatal(err)
		}
		tk, err := store.Ticket(t.Context(), created.ID)
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}

	// Start three waiting jobs on preset "feature".
	tUpdated := pauseFeature("reload-updated")
	tDeletedStep := pauseFeature("reload-deleted-step")
	tDeletedPreset := pauseFeature("reload-deleted-preset")

	// Reload 1: keep gate step "approve-spec", rename following step to "build".
	writePreset("feature", `description: Feature with updated next step
steps:
  - name: checkout
    run: true
  - name: spec
    run: true
  - name: approve-spec
    gate:
      message: Build this spec?
      timeout: 24h
  - name: build
    run: true
`)
	if _, err := srv.Reload(t.Context()); err != nil {
		t.Fatalf("reload 1: %v", err)
	}
	resp, body := f.call(t, http.MethodPost, "/api/v1/tickets/"+tUpdated.ID+"/approve", f.token, map[string]string{"reason": "go"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve after next-step update = %d: %s", resp.StatusCode, body)
	}
	if err := srv.engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	resumed, err := srv.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
	if err != nil || resumed == nil {
		t.Fatalf("assign resumed = %+v, err = %v", resumed, err)
	}
	if resumed.ResumeFromStep != "build" {
		t.Fatalf("ResumeFromStep = %q, want build", resumed.ResumeFromStep)
	}

	// Reload 2: remove the gate step "approve-spec" from preset "feature".
	writePreset("feature", `description: Feature without gate
steps:
  - name: checkout
    run: true
  - name: build
    run: true
`)
	if _, err := srv.Reload(t.Context()); err != nil {
		t.Fatalf("reload 2: %v", err)
	}
	resp, body = f.call(t, http.MethodPost, "/api/v1/tickets/"+tDeletedStep.ID+"/approve", f.token, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "approve-spec") {
		t.Fatalf("approve after gate step removed = %d: %s", resp.StatusCode, body)
	}
	stillWaiting, err := store.Ticket(t.Context(), tDeletedStep.ID)
	if err != nil || stillWaiting.State != tickets.StateWaiting {
		t.Fatalf("ticket should stay waiting after failed approve: %+v, err=%v", stillWaiting, err)
	}
	if hasAudit(parseAuditRecords(t, auditBuf.String()), "gate.approved", tDeletedStep.ID, "") {
		t.Fatalf("failed approve should not emit gate.approved audit record")
	}
	// Deny still works even after gate step was removed.
	if resp, body := f.call(t, http.MethodPost, "/api/v1/tickets/"+tDeletedStep.ID+"/deny", f.token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("deny after gate step removed = %d: %s", resp.StatusCode, body)
	}

	// Reload 3: delete preset "feature" entirely.
	if err := os.Remove(filepath.Join(presetsDir, "feature.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Reload(t.Context()); err != nil {
		t.Fatalf("reload 3: %v", err)
	}
	resp, body = f.call(t, http.MethodPost, "/machinist/jobs/"+tDeletedPreset.ID+"/approve", f.token, nil)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "feature") {
		t.Fatalf("approve after preset removed = %d: %s", resp.StatusCode, body)
	}
	stillWaiting, err = store.Ticket(t.Context(), tDeletedPreset.ID)
	if err != nil || stillWaiting.State != tickets.StateWaiting {
		t.Fatalf("ticket should stay waiting after missing-preset approve: %+v, err=%v", stillWaiting, err)
	}
}

// revisableFactory is gatedFactory with Request changes back to spec, at most
// two rounds.
func revisableFactory() *factory.Factory {
	loaded := gatedFactory()
	preset := loaded.Presets["default"]
	steps := append([]runner.Step(nil), preset.Steps...)
	gate := *steps[2].Gate
	gate.Revise = "spec"
	gate.MaxRevisions = 2
	steps[2].Gate = &gate
	preset.Steps = steps
	loaded.Presets["default"] = preset
	return loaded
}

// pauseAgainAtGate assigns the job's next run and completes it at the gate,
// carrying the control files the run started with, as a runner's gate
// checkpoint does. It returns the run request the runner received.
func pauseAgainAtGate(t *testing.T, f *fixture, ticketID string) *runner.RunRequest {
	t.Helper()
	if _, err := f.store.QueueRun(t.Context(), ticketID, protocol.StepsHarness); err != nil {
		t.Fatal(err)
	}
	runReq, err := f.server.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
	if err != nil || runReq == nil || runReq.TicketID != ticketID {
		t.Fatalf("assign = %+v (want ticket %s), err = %v", runReq, ticketID, err)
	}
	controlFiles := map[string]string{}
	if runReq.Checkpoint != nil {
		maps.Copy(controlFiles, runReq.Checkpoint.ControlFiles)
	}
	completion := protocol.Completion{
		State:    tickets.RunWaiting,
		GateStep: "approve-spec",
		Checkpoint: &protocol.Checkpoint{
			FailedStep: "approve-spec", HeadSHA: "1111111", BaseRef: "origin/main", BaseSHA: "0000000",
			Patch: []byte("spec-patch"), ControlFiles: controlFiles,
		},
		Stages: []protocol.StageResult{
			{Name: "spec", Kind: "step", State: "succeeded"},
			{Name: "approve-spec", Kind: "gate", State: protocol.StageWaiting},
		},
	}
	if resp, body := f.call(t, http.MethodPost, "/api/v1/runs/"+runReq.RunID+"/complete", f.token, completion); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("complete waiting status = %d: %s", resp.StatusCode, body)
	}
	return runReq
}

func gateFeedbackOf(t *testing.T, runReq *runner.RunRequest) protocol.GateFeedback {
	t.Helper()
	if runReq.Checkpoint == nil {
		t.Fatalf("run %s has no checkpoint", runReq.RunID)
	}
	var feedback protocol.GateFeedback
	if err := json.Unmarshal([]byte(runReq.Checkpoint.ControlFiles[protocol.GateFeedbackFile]), &feedback); err != nil {
		t.Fatalf("%s: %v in %v", protocol.GateFeedbackFile, err, runReq.Checkpoint.ControlFiles)
	}
	return feedback
}

func TestGateRequestChangesHTTP(t *testing.T) {
	f := newFixture(t)
	var auditBuf bytes.Buffer
	f.server.auditLog = newAuditLogger(&auditBuf)
	plainGates := gatedFactory()
	f.server.factory = plainGates
	f.server.engine.Factory = plainGates

	feedbackBody := func(text string) map[string]string { return map[string]string{"feedback": text} }
	working := f.run(t, "working-job")
	for path, want := range map[string]int{
		"/api/v1/tickets/" + working.ID + "/request-changes": http.StatusConflict,
		"/machinist/jobs/" + working.ID + "/request-changes": http.StatusConflict,
		"/api/v1/tickets/t_missing/request-changes":          http.StatusNotFound,
	} {
		if resp, body := f.call(t, http.MethodPost, path, f.token, feedbackBody("change it")); resp.StatusCode != want {
			t.Fatalf("POST %s = %d: %s, want %d", path, resp.StatusCode, body, want)
		}
	}

	// A gate without revise does not offer Request changes.
	plain := pauseJobAtGate(t, f, "plain-gate", "spec")
	resp, body := f.call(t, http.MethodPost, "/api/v1/tickets/"+plain.ID+"/request-changes", f.token, feedbackBody("change it"))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "does not offer Request changes") {
		t.Fatalf("request changes on a plain gate = %d: %s, want 409", resp.StatusCode, body)
	}

	revisable := revisableFactory()
	f.server.factory = revisable
	f.server.engine.Factory = revisable
	waiting := pauseJobAtGate(t, f, "revisable-gate", "# Review")
	path := "/api/v1/tickets/" + waiting.ID + "/request-changes"
	for _, tc := range []struct {
		name string
		body any
		want string
	}{
		{"no body", nil, "feedback is required"},
		{"blank feedback", feedbackBody("   "), "feedback is required"},
		{"too long", feedbackBody(strings.Repeat("a", maxGateFeedbackBytes+1)), "keep it under 4096"},
	} {
		resp, body := f.call(t, http.MethodPost, path, f.token, tc.body)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), tc.want) {
			t.Fatalf("%s = %d: %s, want 400 with %q", tc.name, resp.StatusCode, body, tc.want)
		}
	}
	if got, _ := f.store.Ticket(t.Context(), waiting.ID); got.State != tickets.StateWaiting {
		t.Fatalf("state after refused requests = %q, want waiting", got.State)
	}

	// Round 1 through /api/v1: the job goes back to spec with the gate's
	// workspace, and the runner gets the feedback in gate-feedback.json.
	resp, body = f.call(t, http.MethodPost, path, f.token, feedbackBody("  Item 2 is a harmless scan: note only.  "))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("round 1 = %d: %s", resp.StatusCode, body)
	}
	var revised tickets.Ticket
	if err := json.Unmarshal(body, &revised); err != nil {
		t.Fatal(err)
	}
	if revised.State != tickets.StateWorking || revised.Gate == nil || revised.Gate.Decision != tickets.GateDecisionChangesRequested || revised.Gate.Revisions != 1 || revised.Gate.Reason != "Item 2 is a harmless scan: note only." {
		t.Fatalf("after round 1: %+v gate %+v", revised.State, revised.Gate)
	}
	first := pauseAgainAtGate(t, f, waiting.ID)
	if first.ResumeFromStep != "spec" {
		t.Fatalf("round 1 run resumes from %q, want spec", first.ResumeFromStep)
	}
	if feedback := gateFeedbackOf(t, first); feedback.Gate != "approve-spec" || len(feedback.Rounds) != 1 || feedback.Rounds[0].Round != 1 || feedback.Rounds[0].Feedback != "Item 2 is a harmless scan: note only." || feedback.Rounds[0].By == "" {
		t.Fatalf("round 1 feedback = %+v", feedback)
	}
	if !strings.Contains(first.Prompt, `Requested changes at gate "approve-spec" (round 1): Item 2 is a harmless scan: note only.`) {
		t.Fatalf("round 1 prompt lacks the request:\n%s", first.Prompt)
	}

	// Round 2 through the Run API keeps round 1 and adds the new one.
	resp, body = f.call(t, http.MethodPost, "/machinist/jobs/"+waiting.ID+"/request-changes", f.token, feedbackBody("Item 3 is tracked in #2238."))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("round 2 = %d: %s", resp.StatusCode, body)
	}
	second := pauseAgainAtGate(t, f, waiting.ID)
	if feedback := gateFeedbackOf(t, second); len(feedback.Rounds) != 2 || feedback.Rounds[0].Feedback != "Item 2 is a harmless scan: note only." || feedback.Rounds[1].Round != 2 || feedback.Rounds[1].Feedback != "Item 3 is tracked in #2238." {
		t.Fatalf("round 2 feedback = %+v", feedback.Rounds)
	}

	// The gate allows two rounds: the third is refused and the job keeps waiting.
	resp, body = f.call(t, http.MethodPost, path, f.token, feedbackBody("one more"))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "used all its Request changes rounds") {
		t.Fatalf("round 3 = %d: %s, want 409", resp.StatusCode, body)
	}
	if got, _ := f.store.Ticket(t.Context(), waiting.ID); got.State != tickets.StateWaiting || got.Gate == nil || got.Gate.Revisions != 2 {
		t.Fatalf("after round 3: %+v", got.Gate)
	}

	// After approval, the next steps still see every round.
	if resp, body := f.call(t, http.MethodPost, "/api/v1/tickets/"+waiting.ID+"/approve", f.token, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("approve = %d: %s", resp.StatusCode, body)
	}
	if _, err := f.store.QueueRun(t.Context(), waiting.ID, protocol.StepsHarness); err != nil {
		t.Fatal(err)
	}
	approvedRun, err := f.server.engine.Assign(t.Context(), "runner-1", []string{protocol.StepsHarness}, nil, false)
	if err != nil || approvedRun == nil {
		t.Fatalf("assign after approval = %+v, %v", approvedRun, err)
	}
	if approvedRun.ResumeFromStep != "implement" || len(gateFeedbackOf(t, approvedRun).Rounds) != 2 {
		t.Fatalf("approved run resumes from %q with %+v", approvedRun.ResumeFromStep, gateFeedbackOf(t, approvedRun))
	}

	records := parseAuditRecords(t, auditBuf.String())
	if !hasAudit(records, "gate.changes_requested", waiting.ID, "") {
		t.Fatalf("missing gate.changes_requested audit record in %+v", records)
	}
}

func TestGateRequestChangesMCP(t *testing.T) {
	f := newFixture(t)
	revisable := revisableFactory()
	f.server.factory = revisable
	f.server.engine.Factory = revisable
	readToken := f.newScopedToken(t, "mcp-reader", tickets.ScopeRead)
	runToken := f.newScopedToken(t, "mcp-operator", tickets.ScopeRun)
	waiting := pauseJobAtGate(t, f, "mcp-revise", "# Review")

	if res := f.mcpTool(t, readToken, "request_changes", map[string]any{"id": waiting.ID, "feedback": "x"}); !res.IsError || !strings.Contains(res.Content[0].Text, `scope "run" is required`) {
		t.Fatalf("read token = %+v, want scope error", res)
	}
	if res := f.mcpTool(t, runToken, "request_changes", map[string]any{"id": waiting.ID, "feedback": " "}); !res.IsError || !strings.Contains(res.Content[0].Text, "feedback is required") {
		t.Fatalf("blank feedback = %+v, want an error", res)
	}
	if res := f.mcpTool(t, runToken, "request_changes", map[string]any{"id": "t_missing", "feedback": "x"}); !res.IsError || !strings.Contains(res.Content[0].Text, "not found") {
		t.Fatalf("missing job = %+v, want not found", res)
	}
	detail := decodeMCPToolJSON[mcpJobDetail](t, f.mcpTool(t, runToken, "request_changes", map[string]any{"id": waiting.ID, "feedback": "Shorter summary."}))
	if detail.Gate == nil || detail.Gate.Decision != tickets.GateDecisionChangesRequested || detail.Gate.Revisions != 1 {
		t.Fatalf("request_changes result gate = %+v", detail.Gate)
	}
}

func TestTicketDetailShowsRequestChangesState(t *testing.T) {
	f := newFixture(t)
	revisable := revisableFactory()
	f.server.factory = revisable
	f.server.engine.Factory = revisable
	type detail struct {
		GateRevise *struct {
			Step         string   `json:"step"`
			MaxRevisions int      `json:"max_revisions"`
			Rerun        []string `json:"rerun"`
		} `json:"gate_revise"`
		GateRounds []tickets.GateRound `json:"gate_rounds"`
	}
	get := func(id string) detail {
		t.Helper()
		resp, body := f.call(t, http.MethodGet, "/api/v1/tickets/"+id, f.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("get ticket = %d: %s", resp.StatusCode, body)
		}
		var got detail
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	waiting := pauseJobAtGate(t, f, "revise-detail", "# Review")
	first := get(waiting.ID)
	if first.GateRevise == nil || first.GateRevise.Step != "spec" || first.GateRevise.MaxRevisions != 2 || strings.Join(first.GateRevise.Rerun, ",") != "spec" || len(first.GateRounds) != 0 {
		t.Fatalf("first pass = %+v rounds %+v", first.GateRevise, first.GateRounds)
	}
	if resp, body := f.call(t, http.MethodPost, "/api/v1/tickets/"+waiting.ID+"/request-changes", f.token, map[string]string{"feedback": "Shorter summary."}); resp.StatusCode != http.StatusOK {
		t.Fatalf("request changes = %d: %s", resp.StatusCode, body)
	}
	if working := get(waiting.ID); working.GateRevise != nil || working.GateRounds != nil {
		t.Fatalf("a working job shows gate state: %+v", working)
	}
	pauseAgainAtGate(t, f, waiting.ID)
	again := get(waiting.ID)
	if again.GateRevise == nil || len(again.GateRounds) != 1 || again.GateRounds[0].Round != 1 || again.GateRounds[0].Feedback != "Shorter summary." {
		t.Fatalf("second pass = %+v rounds %+v", again.GateRevise, again.GateRounds)
	}

	// A reload that takes revise away hides the button but keeps the rounds.
	plainGates := gatedFactory()
	f.server.factory = plainGates
	f.server.engine.Factory = plainGates
	if reloaded := get(waiting.ID); reloaded.GateRevise != nil || len(reloaded.GateRounds) != 1 {
		t.Fatalf("after a reload without revise = %+v rounds %+v", reloaded.GateRevise, reloaded.GateRounds)
	}

	// A gate without revise offers nothing.
	if plain := get(pauseJobAtGate(t, f, "plain-detail", "spec").ID); plain.GateRevise != nil {
		t.Fatalf("plain gate shows revise %+v", plain.GateRevise)
	}
}
