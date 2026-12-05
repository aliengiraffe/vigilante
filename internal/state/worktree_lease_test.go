package state

import (
	"encoding/json"
	"testing"
)

func TestSessionWorktreeLeaseRoundTripAndLegacyState(t *testing.T) {
	var legacy Session
	if err := json.Unmarshal([]byte(`{"repo":"o/r","issue_number":1,"branch":"b","worktree_path":"/repo/.worktrees/vigilante/issue-1","status":"running"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.WorktreeLease != nil || legacy.WorktreeLease.Active() {
		t.Fatalf("legacy state must decode without a lease, got %+v", legacy.WorktreeLease)
	}

	leased := Session{Repo: "o/r", IssueNumber: 2, WorktreePath: "/pool/slot 1/r", WorktreeLease: &WorktreeLease{Backend: "treehouse", ID: "lease-2", Holder: "vigilante:o/r#2:ab", LeasedAt: "t"}}
	data, err := json.Marshal(leased)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Session
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WorktreeLease == nil || *decoded.WorktreeLease != *leased.WorktreeLease || !decoded.WorktreeLease.Active() {
		t.Fatalf("lease did not round-trip: %+v", decoded.WorktreeLease)
	}
	decoded.WorktreeLease.ReleasedAt = "later"
	if decoded.WorktreeLease.Active() {
		t.Fatal("released lease must not be active")
	}
}
