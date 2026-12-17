//go:build !windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// nervScriptReceipt mirrors the detached script receipt fields read by NERV's
// internal/app/release_scripts.go (ReconcileScriptReceipt / recordScriptMilestoneState).
// NERV reads candidate_sha (never legacy sha), completed_at (never legacy finished_at),
// and treats only status == "passed" as passing.
type nervScriptReceipt struct {
	ReleaseID    string `json:"release_id"`
	MilestoneID  string `json:"milestone_id"`
	Version      string `json:"version"`
	CandidateSHA string `json:"candidate_sha"`
	Status       string `json:"status"`
	Summary      string `json:"summary"`
	RolledBack   bool   `json:"rolled_back"`
	Error        string `json:"error"`
	StartedAt    string `json:"started_at"`
	CompletedAt  string `json:"completed_at"`
	FinishedAt   string `json:"finished_at"`
	LogTail      string `json:"log_tail"`
}

// assertReceiptContractFields verifies that the receipt JSON written by
// scripts/release-replace-local.sh contains all required NERV ScriptMilestoneReceipt
// fields (release_id, milestone_id, candidate_sha, status, completed_at) with valid
// values, while keeping legacy sha/finished_at aligned for backward compatibility.
func assertReceiptContractFields(t *testing.T, path, wantReleaseID, wantMilestoneID, wantSHA, wantStatus string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read receipt %s: %v", path, err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("parse receipt JSON %s: %v", path, err)
	}
	requireString := func(key string) string {
		v, ok := fields[key]
		if !ok {
			t.Errorf("receipt %s missing required JSON field %q", path, key)
			return ""
		}
		s, ok := v.(string)
		if !ok {
			t.Errorf("receipt %s field %q has type %T, want string", path, key, v)
			return ""
		}
		return s
	}
	if got := requireString("release_id"); got != wantReleaseID {
		t.Errorf("release_id = %q, want %q", got, wantReleaseID)
	}
	if got := requireString("milestone_id"); got != wantMilestoneID {
		t.Errorf("milestone_id = %q, want %q", got, wantMilestoneID)
	}
	if got := requireString("candidate_sha"); got != wantSHA {
		t.Errorf("candidate_sha = %q, want %q", got, wantSHA)
	}
	if got := requireString("status"); got != wantStatus {
		t.Errorf("status = %q, want %q", got, wantStatus)
	} else if wantStatus != "dry-run" && got != "passed" && got != "failed" {
		t.Errorf("NERV receipt status = %q, must be passed or failed", got)
	}
	completedAt := requireString("completed_at")
	if completedAt == "" {
		t.Errorf("completed_at must be non-empty")
	} else if _, err := time.Parse(time.RFC3339, completedAt); err != nil {
		t.Errorf("completed_at = %q is not valid RFC3339: %v", completedAt, err)
	}
	if got := requireString("sha"); got != wantSHA {
		t.Errorf("legacy compat sha = %q, want %q", got, wantSHA)
	}
	if got := requireString("finished_at"); got != completedAt {
		t.Errorf("legacy compat finished_at = %q, want completed_at %q", got, completedAt)
	}
}

// reconcileNERVScriptReceipt evaluates a script receipt JSON using NERV's rules:
// candidate_sha must match wantSHA and status must be "passed".
func reconcileNERVScriptReceipt(path, wantReleaseID, wantMilestoneID, wantSHA string) (nervScriptReceipt, bool, string) {
	var rcpt nervScriptReceipt
	raw, err := os.ReadFile(path)
	if err != nil {
		return rcpt, false, fmt.Sprintf("read receipt: %v", err)
	}
	if err := json.Unmarshal(raw, &rcpt); err != nil {
		return rcpt, false, fmt.Sprintf("parse receipt JSON: %v", err)
	}
	if strings.TrimSpace(rcpt.ReleaseID) != "" && rcpt.ReleaseID != wantReleaseID {
		return rcpt, false, fmt.Sprintf("release_id mismatch: got %q, want %q", rcpt.ReleaseID, wantReleaseID)
	}
	if strings.TrimSpace(rcpt.MilestoneID) != "" && rcpt.MilestoneID != wantMilestoneID {
		return rcpt, false, fmt.Sprintf("milestone_id mismatch: got %q, want %q", rcpt.MilestoneID, wantMilestoneID)
	}
	gotSHA := strings.TrimSpace(rcpt.CandidateSHA)
	if gotSHA == "" || !strings.EqualFold(gotSHA, strings.TrimSpace(wantSHA)) {
		return rcpt, false, "script result belongs to a different candidate"
	}
	if strings.TrimSpace(rcpt.Status) != "passed" {
		return rcpt, false, fmt.Sprintf("status %q is not passed", rcpt.Status)
	}
	return rcpt, true, ""
}

type replaceScriptEnv struct {
	scriptPath  string
	stateDir    string
	nervRoot    string
	socketDir   string
	receiptPath string
	binPath     string
	updateLog   string
}

func newReplaceScriptEnv(t *testing.T, initialVersion, initialCommit, updateBehavior string) replaceScriptEnv {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	nervRoot := filepath.Join(root, "nerv")
	socketDir := filepath.Join(root, "sockets")
	receiptPath := filepath.Join(root, "nerv-receipts", "REL-v0.46.0__replace-local.json")
	binPath := filepath.Join(root, "bin", "magi")
	updateLog := filepath.Join(root, "update-core.log")
	for _, dir := range []string{stateDir, nervRoot, socketDir, filepath.Dir(binPath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "release-replace-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("release-replace-local.sh not found at %s: %v", scriptPath, err)
	}

	writeFakeMagiBinary(t, binPath, initialVersion, initialCommit, updateLog, updateBehavior)
	return replaceScriptEnv{
		scriptPath:  scriptPath,
		stateDir:    stateDir,
		nervRoot:    nervRoot,
		socketDir:   socketDir,
		receiptPath: receiptPath,
		binPath:     binPath,
		updateLog:   updateLog,
	}
}

func writeFakeMagiBinary(t *testing.T, binPath, ver, commit, updateLog, updateBehavior string) {
	t.Helper()
	versionLine := fmt.Sprintf("magi %s (commit %s, built 2026-12-17T07:47:50Z)", ver, commit)
	body := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  --version)
    echo %q
    exit 0
    ;;
  --update-core)
    echo "called" >> %q
%s
    ;;
  *)
    echo "unexpected arg: ${1:-}" >&2
    exit 2
    ;;
esac
`, versionLine, updateLog, updateBehavior)
	if err := os.WriteFile(binPath, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (e replaceScriptEnv) run(t *testing.T, releaseID, milestoneID, version, sha string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{e.scriptPath}, args...)...)
	cmd.Env = append(os.Environ(),
		"NERV_VERSION="+version,
		"NERV_CANDIDATE_SHA="+sha,
		"NERV_RELEASE_ID="+releaseID,
		"NERV_MILESTONE_ID="+milestoneID,
		"NERV_RECEIPT_PATH="+e.receiptPath,
		"RELEASE_REPLACE_BIN="+e.binPath,
		"RELEASE_REPLACE_STATE_DIR="+e.stateDir,
		"RELEASE_REPLACE_NERV_ROOT="+e.nervRoot,
		"RELEASE_REPLACE_SOCKET_DIRS="+e.socketDir,
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode(), string(out)
	}
	t.Fatalf("failed to execute %s: %v", e.scriptPath, err)
	return -1, string(out)
}

func TestNERVScriptReceiptContractRejectsLegacyFields(t *testing.T) {
	const (
		releaseID   = "REL-v0.46.0"
		milestoneID = "replace-local"
		targetSHA   = "8afccd642950c0addc91e8855425fad2460e7d95"
	)
	cases := []struct {
		name     string
		jsonBody string
		wantSub  string
	}{
		{
			name:     "legacy_sha_and_succeeded",
			jsonBody: `{"release_id":"REL-v0.46.0","milestone_id":"replace-local","sha":"8afccd642950c0addc91e8855425fad2460e7d95","status":"succeeded"}`,
			wantSub:  "different candidate",
		},
		{
			name:     "candidate_sha_with_succeeded",
			jsonBody: `{"release_id":"REL-v0.46.0","milestone_id":"replace-local","candidate_sha":"8afccd642950c0addc91e8855425fad2460e7d95","status":"succeeded"}`,
			wantSub:  "not passed",
		},
		{
			name:     "passed_without_candidate_sha",
			jsonBody: `{"release_id":"REL-v0.46.0","milestone_id":"replace-local","sha":"8afccd642950c0addc91e8855425fad2460e7d95","status":"passed"}`,
			wantSub:  "different candidate",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "receipt.json")
			if err := os.WriteFile(p, []byte(tc.jsonBody), 0o600); err != nil {
				t.Fatal(err)
			}
			_, ok, reason := reconcileNERVScriptReceipt(p, releaseID, milestoneID, targetSHA)
			if ok {
				t.Fatalf("expected NERV contract rejection for %s, but it passed", tc.name)
			}
			if !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantSub)
			}
		})
	}
}

func TestReleaseReplaceLocalReceiptMatchesNERVContract(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	const (
		releaseID   = "REL-v0.46.0"
		milestoneID = "replace-local"
		targetSHA   = "8afccd642950c0addc91e8855425fad2460e7d95"
		otherSHA    = "03139c97411b61fc8fa23dcdfdb9f17e7f682ae5"
	)

	t.Run("upgrade_success_passes_matching_sha_and_rejects_other_sha", func(t *testing.T) {
		// Replace the fake binary with 0.46.0 during --update-core.
		updateCmd := `cat > "$0" <<'EOF'
#!/usr/bin/env bash
if [[ "${1:-}" == "--version" ]]; then
  echo "magi 0.46.0 (commit 8afccd642, built 2026-12-17T07:47:50Z)"
  exit 0
fi
exit 0
EOF
chmod 755 "$0"
echo "updated 0.45.0 -> v0.46.0"
exit 0`
		env := newReplaceScriptEnv(t, "0.45.0", "03139c974", updateCmd)

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA)
		if rc != 0 {
			t.Fatalf("exit code = %d, want 0\noutput:\n%s", rc, out)
		}
		rcpt, ok, reason := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA)
		if !ok {
			t.Fatalf("NERV reconciliation rejected successful receipt: %s (receipt=%+v)", reason, rcpt)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "passed")
		if rcpt.CandidateSHA != targetSHA {
			t.Errorf("candidate_sha = %q, want %q", rcpt.CandidateSHA, targetSHA)
		}
		if rcpt.Status != "passed" {
			t.Errorf("status = %q, want passed", rcpt.Status)
		}
		if _, okOther, reasonOther := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, otherSHA); okOther {
			t.Fatalf("receipt unexpectedly passed for a different SHA %s", otherSHA)
		} else if !strings.Contains(reasonOther, "different candidate") {
			t.Errorf("different SHA reason = %q, want different candidate", reasonOther)
		}
	})

	t.Run("already_current_is_idempotent_and_passes", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.46.0", "8afccd642", "exit 99")

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA)
		if rc != 0 {
			t.Fatalf("exit code = %d, want 0\noutput:\n%s", rc, out)
		}
		if _, err := os.Stat(env.updateLog); !os.IsNotExist(err) {
			t.Fatalf("--update-core must not run when binary is already at target version")
		}
		rcpt, ok, reason := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA)
		if !ok {
			t.Fatalf("NERV reconciliation rejected idempotent receipt: %s (receipt=%+v)", reason, rcpt)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "passed")
	})

	t.Run("update_failure_records_candidate_sha_and_failed_and_does_not_pass", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.45.0", "03139c974", "echo 'download failed' >&2; exit 1")

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA)
		if rc != 1 {
			t.Fatalf("exit code = %d, want 1\noutput:\n%s", rc, out)
		}
		rcpt, ok, reason := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA)
		if ok {
			t.Fatalf("failed update receipt must not pass NERV reconciliation (receipt=%+v)", rcpt)
		}
		if rcpt.CandidateSHA != targetSHA {
			t.Errorf("failed receipt candidate_sha = %q, want %q", rcpt.CandidateSHA, targetSHA)
		}
		if rcpt.Status != "failed" {
			t.Errorf("failed receipt status = %q, want failed (reason=%s)", rcpt.Status, reason)
		}
		if !rcpt.RolledBack {
			t.Errorf("failed receipt rolled_back = false, want true")
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "failed")
	})

	t.Run("lock_contention_records_candidate_sha_and_failed_and_does_not_pass", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.46.0", "8afccd642", "exit 0")
		lockDir := filepath.Join(env.stateDir, "lock")
		if err := os.MkdirAll(lockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockDir, "pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA)
		if rc != 3 {
			t.Fatalf("exit code = %d, want 3\noutput:\n%s", rc, out)
		}
		rcpt, ok, _ := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA)
		if ok {
			t.Fatalf("lock failure receipt must not pass NERV reconciliation")
		}
		if rcpt.CandidateSHA != targetSHA || rcpt.Status != "failed" {
			t.Errorf("lock failure receipt = {candidate_sha:%q status:%q}, want {%q failed}", rcpt.CandidateSHA, rcpt.Status, targetSHA)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "failed")
	})

	t.Run("dry_run_never_touches_nerv_receipt_and_dry_run_receipt_does_not_pass", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.45.0", "03139c974", "exit 99")

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA, "--dry-run")
		if rc != 0 {
			t.Fatalf("exit code = %d, want 0\noutput:\n%s", rc, out)
		}
		if _, err := os.Stat(env.updateLog); !os.IsNotExist(err) {
			t.Fatalf("--dry-run must not invoke --update-core")
		}
		if _, err := os.Stat(env.receiptPath); !os.IsNotExist(err) {
			t.Fatalf("--dry-run must not write NERV_RECEIPT_PATH (%s)", env.receiptPath)
		}
		dryReceipt := filepath.Join(env.stateDir, "receipt.dry-run.json")
		rcpt, ok, reason := reconcileNERVScriptReceipt(dryReceipt, releaseID, milestoneID, targetSHA)
		if ok {
			t.Fatalf("dry-run receipt must not pass NERV reconciliation (receipt=%+v)", rcpt)
		}
		if rcpt.CandidateSHA != targetSHA {
			t.Errorf("dry-run receipt candidate_sha = %q, want %q", rcpt.CandidateSHA, targetSHA)
		}
		if rcpt.Status != "dry-run" {
			t.Errorf("dry-run receipt status = %q, want dry-run (reason=%s)", rcpt.Status, reason)
		}
		assertReceiptContractFields(t, dryReceipt, releaseID, milestoneID, targetSHA, "dry-run")
	})

	t.Run("missing_binary_records_failed_and_required_fields", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.45.0", "03139c974", "exit 0")
		if err := os.Remove(env.binPath); err != nil {
			t.Fatal(err)
		}

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA)
		if rc != 1 {
			t.Fatalf("exit code = %d, want 1\noutput:\n%s", rc, out)
		}
		if rcpt, ok, _ := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA); ok {
			t.Fatalf("missing binary receipt must not pass NERV reconciliation (receipt=%+v)", rcpt)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "failed")
	})
}

func TestReleaseReplaceLocalRepairLegacyReceipt(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	const (
		releaseID   = "REL-v0.46.0"
		milestoneID = "replace-local"
		targetSHA   = "8afccd642950c0addc91e8855425fad2460e7d95"
		otherSHA    = "03139c97411b61fc8fa23dcdfdb9f17e7f682ae5"
	)

	legacyV046Receipt := `{` +
		`"release_id":"REL-v0.46.0",` +
		`"milestone_id":"replace-local",` +
		`"version":"0.46.0",` +
		`"sha":"8afccd642950c0addc91e8855425fad2460e7d95",` +
		`"status":"succeeded",` +
		`"summary":"binary updated 0.45.0 -> 0.46.0",` +
		`"rolled_back":false,` +
		`"error":"",` +
		`"started_at":"2026-12-17T07:50:34Z",` +
		`"finished_at":"2026-12-17T07:50:51Z",` +
		`"log_tail":"updated 0.45.0 -> v0.46.0"` +
		`}`

	t.Run("repairs_verified_v046_receipt_without_redeploy", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.46.0", "8afccd642", "exit 99")
		if err := os.MkdirAll(filepath.Dir(env.receiptPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(env.receiptPath, []byte(legacyV046Receipt), 0o600); err != nil {
			t.Fatal(err)
		}

		// Pre-condition: legacy receipt fails NERV reconciliation.
		if _, ok, _ := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA); ok {
			t.Fatalf("legacy receipt should fail NERV reconciliation before repair")
		}

		// Dry-run verifies without modifying the file.
		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA, "--repair-receipt", "--dry-run")
		if rc != 0 {
			t.Fatalf("--repair-receipt --dry-run exit = %d, want 0\noutput:\n%s", rc, out)
		}
		if _, ok, _ := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA); ok {
			t.Fatalf("--repair-receipt --dry-run must not modify the receipt file")
		}

		// Actual repair updates only schema fields and never re-runs --update-core.
		rc, out = env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA, "--repair-receipt")
		if rc != 0 {
			t.Fatalf("--repair-receipt exit = %d, want 0\noutput:\n%s", rc, out)
		}
		if _, err := os.Stat(env.updateLog); !os.IsNotExist(err) {
			t.Fatalf("--repair-receipt must not invoke --update-core")
		}
		rcpt, ok, reason := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, targetSHA)
		if !ok {
			t.Fatalf("repaired receipt failed NERV reconciliation: %s (receipt=%+v)", reason, rcpt)
		}
		if rcpt.CandidateSHA != targetSHA || rcpt.Status != "passed" {
			t.Errorf("repaired receipt = {candidate_sha:%q status:%q}, want {%q passed}", rcpt.CandidateSHA, rcpt.Status, targetSHA)
		}
		if rcpt.StartedAt != "2026-12-17T07:50:34Z" || rcpt.CompletedAt != "2026-12-17T07:50:51Z" || rcpt.FinishedAt != "2026-12-17T07:50:51Z" {
			t.Errorf("repaired receipt lost original timestamps: started=%q completed=%q finished=%q", rcpt.StartedAt, rcpt.CompletedAt, rcpt.FinishedAt)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "passed")
		if _, okOther, _ := reconcileNERVScriptReceipt(env.receiptPath, releaseID, milestoneID, otherSHA); okOther {
			t.Fatalf("repaired receipt must still fail NERV SHA equality check for other SHA")
		}
	})

	t.Run("repairs_legacy_receipt_without_timestamps_populates_completed_at", func(t *testing.T) {
		env := newReplaceScriptEnv(t, "0.46.0", "8afccd642", "exit 99")
		if err := os.MkdirAll(filepath.Dir(env.receiptPath), 0o755); err != nil {
			t.Fatal(err)
		}
		noTimestampReceipt := `{"release_id":"REL-v0.46.0","milestone_id":"replace-local","version":"0.46.0","sha":"8afccd642950c0addc91e8855425fad2460e7d95","status":"succeeded"}`
		if err := os.WriteFile(env.receiptPath, []byte(noTimestampReceipt), 0o600); err != nil {
			t.Fatal(err)
		}

		rc, out := env.run(t, releaseID, milestoneID, "v0.46.0", targetSHA, "--repair-receipt")
		if rc != 0 {
			t.Fatalf("--repair-receipt exit = %d, want 0\noutput:\n%s", rc, out)
		}
		assertReceiptContractFields(t, env.receiptPath, releaseID, milestoneID, targetSHA, "passed")
	})

	rejectCases := []struct {
		name       string
		receipt    string
		binVer     string
		binCommit  string
		runRelID   string
		runMileID  string
		runSHA     string
		wantErrSub string
	}{
		{
			name:       "release_id_mismatch",
			receipt:    legacyV046Receipt,
			binVer:     "0.46.0",
			binCommit:  "8afccd642",
			runRelID:   "REL-v0.45.0",
			runMileID:  milestoneID,
			runSHA:     targetSHA,
			wantErrSub: "release_id mismatch",
		},
		{
			name:       "milestone_id_mismatch",
			receipt:    legacyV046Receipt,
			binVer:     "0.46.0",
			binCommit:  "8afccd642",
			runRelID:   releaseID,
			runMileID:  "other-milestone",
			runSHA:     targetSHA,
			wantErrSub: "milestone_id mismatch",
		},
		{
			name:       "candidate_sha_mismatch",
			receipt:    legacyV046Receipt,
			binVer:     "0.46.0",
			binCommit:  "03139c974",
			runRelID:   releaseID,
			runMileID:  milestoneID,
			runSHA:     otherSHA,
			wantErrSub: "candidate_sha mismatch",
		},
		{
			name:       "failed_receipt_refused",
			receipt:    strings.Replace(legacyV046Receipt, `"succeeded"`, `"failed"`, 1),
			binVer:     "0.46.0",
			binCommit:  "8afccd642",
			runRelID:   releaseID,
			runMileID:  milestoneID,
			runSHA:     targetSHA,
			wantErrSub: "not eligible for recovery",
		},
		{
			name:       "installed_version_mismatch",
			receipt:    legacyV046Receipt,
			binVer:     "0.45.0",
			binCommit:  "8afccd642",
			runRelID:   releaseID,
			runMileID:  milestoneID,
			runSHA:     targetSHA,
			wantErrSub: "installed binary version mismatch",
		},
		{
			name:       "installed_commit_mismatch",
			receipt:    legacyV046Receipt,
			binVer:     "0.46.0",
			binCommit:  "deadbeef0",
			runRelID:   releaseID,
			runMileID:  milestoneID,
			runSHA:     targetSHA,
			wantErrSub: "does not match candidate_sha",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			env := newReplaceScriptEnv(t, tc.binVer, tc.binCommit, "exit 99")
			if err := os.MkdirAll(filepath.Dir(env.receiptPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(env.receiptPath, []byte(tc.receipt), 0o600); err != nil {
				t.Fatal(err)
			}
			rc, out := env.run(t, tc.runRelID, tc.runMileID, "v0.46.0", tc.runSHA, "--repair-receipt")
			if rc == 0 {
				t.Fatalf("--repair-receipt unexpectedly succeeded for %s\noutput:\n%s", tc.name, out)
			}
			if !strings.Contains(out, tc.wantErrSub) {
				t.Errorf("output = %q, want substring %q", out, tc.wantErrSub)
			}
			after, err := os.ReadFile(env.receiptPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != tc.receipt {
				t.Errorf("failed --repair-receipt modified receipt file")
			}
		})
	}
}
