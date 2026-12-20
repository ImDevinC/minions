package pilot_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/imdevinc/minions/orchestrator/internal/pilot"
)

// TestCandidateSavesPublicationMetadata verifies that a valid change reaches verification with its description.
func TestCandidateSavesPublicationMetadata(t *testing.T) {
	patch := "diff --git a/characters.go b/characters.go\n"
	base := strings.Repeat("a", 40)
	output := fmt.Sprintf("%s:%x\n%s", base, sha256.Sum256([]byte(patch)), patch)
	for _, metadata := range []string{
		`{"subject":"feat(client): add character filters","summary":"Filter by user ID or Discord ID."}`,
		"```json\n" + `{"subject":"feat(client): add character filters","summary":"Filter by user ID or Discord ID."}` + "\n```",
	} {
		update := pilot.ParseCandidate(output, metadata)
		if update.Failure != "" || update.Step != "verify" || update.Base != base || update.Patch != patch ||
			update.Subject != "feat(client): add character filters" || update.Summary != "Filter by user ID or Discord ID." {
			t.Fatalf("metadata %q: unexpected checkpoint %+v", metadata, update)
		}
	}
}

// TestCandidateRejectsInvalidPublicationMetadata verifies that the publisher cannot receive an undescribed patch.
func TestCandidateRejectsInvalidPublicationMetadata(t *testing.T) {
	patch := "diff --git a/characters.go b/characters.go\n"
	output := fmt.Sprintf("%s:%x\n%s", strings.Repeat("a", 40), sha256.Sum256([]byte(patch)), patch)
	for _, metadata := range []string{
		"",
		`{"subject":"add character filters","summary":"Filter by user ID or Discord ID."}`,
		`{"subject":"fix: forward character filters\nExtra line","summary":"Filter by user ID or Discord ID."}`,
		`{"subject":"fix: forward character filters","summary":" "}`,
	} {
		update := pilot.ParseCandidate(output, metadata)
		if !update.Complete || !strings.Contains(update.Failure, "valid commit subject and PR summary") || update.Patch != "" {
			t.Fatalf("metadata %q: unexpected checkpoint %+v", metadata, update)
		}
	}
}

// TestCandidateAllowsNoChanges verifies that an empty patch does not require publication metadata.
func TestCandidateAllowsNoChanges(t *testing.T) {
	output := fmt.Sprintf("%s:%x\n", strings.Repeat("a", 40), sha256.Sum256(nil))
	update := pilot.ParseCandidate(output, "")
	if !update.Complete || update.Failure != "" || update.Evidence != "No changes to publish." {
		t.Fatalf("unexpected checkpoint for empty patch: %+v", update)
	}
}
