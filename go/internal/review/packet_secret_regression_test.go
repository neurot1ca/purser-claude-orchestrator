package review

import (
	"strings"
	"testing"
)

func TestBuildReviewPacketRedactsPEMBlocksAndSecretPatterns(t *testing.T) {
	diff := "diff --git a/keys.txt b/keys.txt\r\n--- a/keys.txt\r\n+++ b/keys.txt\r\n@@ -0,0 +1,20 @@\r\n+-----BEGIN ENCRYPTED PRIVATE KEY-----\r\n+base64-private-material\r\n+-----END ENCRYPTED PRIVATE KEY-----\r\n"
	secrets := []string{
		"AI" + "za0123456789abcdefghijklmnop",
		"xo" + "xb-1234567890-abcdefghijklmnop",
		"gh" + "o_0123456789abcdefghijklmnopqrstuv",
		"AS" + "IA1234567890ABCDEF",
		"gl" + "pat-0123456789abcdefghijkl",
		"np" + "m_0123456789abcdefghijklmnop",
		"py" + "pi-0123456789abcdefghijklmnop",
	}
	for _, secret := range secrets {
		diff += "+token=" + secret + "\r\n"
	}
	materials := regressionPacketMaterials(diff)
	got := BuildReviewPacket(materials, 1<<20)
	ready, ok := got.(PacketReady)
	if !ok {
		t.Fatalf("BuildReviewPacket() = %#v, want ready", got)
	}
	for _, secret := range append(secrets, "base64-private-material", "ENCRYPTED PRIVATE KEY") {
		if strings.Contains(ready.Packet["delegated_diff"], secret) {
			t.Errorf("delegated_diff still contains %q", secret)
		}
	}
	if strings.Count(ready.Packet["delegated_diff"], diffRedactionMarker) < 10 {
		t.Fatalf("redacted diff has %d markers, want at least 10", strings.Count(ready.Packet["delegated_diff"], diffRedactionMarker))
	}
}

func TestBuildReviewPacketRejectsNarrativePacketField(t *testing.T) {
	materials := regressionPacketMaterials("diff --git a/test.go b/test.go\n--- a/test.go\n+++ b/test.go\n@@ -0,0 +1 @@\n+const message = \"test text\"\n")
	materials["objective"] = "implementer narrative: must remain rejected outside diff"
	got := BuildReviewPacket(materials, 1<<20)
	if omitted, ok := got.(PacketOmitted); !ok || omitted.Code != "REVIEW_PACKET_SENSITIVE_CONTENT" {
		t.Fatalf("BuildReviewPacket() = %#v, want sensitive-content omission", got)
	}
}

func TestBuildReviewPacketTracksPEMPerDiffSide(t *testing.T) {
	diff := "diff --git a/key.pem b/key.pem\r\n--- a/key.pem\r\n+++ b/key.pem\r\n@@ -1,2 +1,3 @@\r\n -----BEGIN PRIVATE KEY-----\r\n------END PRIVATE KEY-----\r\n+added-private-material\r\n+-----END PRIVATE KEY-----\r\n"
	got := BuildReviewPacket(regressionPacketMaterials(diff), 1<<20)
	ready, ok := got.(PacketReady)
	if !ok {
		t.Fatalf("BuildReviewPacket() = %#v, want ready", got)
	}
	redacted := ready.Packet["delegated_diff"]
	if strings.Contains(redacted, "added-private-material") || strings.Contains(redacted, "PRIVATE KEY") {
		t.Fatalf("PEM content leaked across diff sides: %q", redacted)
	}
	if strings.Count(redacted, diffRedactionMarker) != 4 || ready.AddedRedactionCount != 2 {
		t.Fatalf("expected four redacted lines, including two additions: %#v", ready)
	}
	if strings.Count(redacted, "\r\n") != 8 {
		t.Fatalf("CRLF line endings changed: %q", redacted)
	}
}

func TestRedactDelegatedDiffHunkStartsInsidePEM(t *testing.T) {
	for _, kind := range []string{"-", "+", " "} {
		t.Run(kind, func(t *testing.T) {
			diff := "diff --git a/key.pem b/key.pem\r\n--- a/key.pem\r\n+++ b/key.pem\r\n@@ -1 +1 @@\r\n unchanged-earlier-hunk\r\n@@ -10,3 +10,3 @@\r\n" +
				kind + "body-private-material\r\n" +
				kind + "ghp_0123456789abcdefghijkl ghp_abcdefghijkl0123456789\r\n" +
				kind + "-----END PRIVATE KEY-----\r\n unchanged-after-key\r\n"
			got, ok := redactDelegatedDiff(diff)
			if !ok {
				t.Fatal("redactDelegatedDiff rejected a redactable hunk")
			}
			if strings.Contains(got.text, "private-material") || strings.Contains(got.text, "PRIVATE KEY") || strings.Contains(got.text, "ghp_") {
				t.Fatalf("mid-block key content leaked: %q", got.text)
			}
			wantAdded := 0
			if kind == "+" {
				wantAdded = 3
			}
			if got.count != 3 || got.addedCount != wantAdded || len(got.files) != 1 || got.files[0] != "key.pem" || len(got.addedFiles) != wantAdded/3 {
				t.Fatalf("incorrect retroactive redaction accounting: %#v", got)
			}
			if !strings.Contains(got.text, " unchanged-earlier-hunk\r\n") || !strings.HasSuffix(got.text, " unchanged-after-key\r\n") || strings.Count(got.text, "\r\n") != strings.Count(diff, "\r\n") {
				t.Fatalf("hunk boundaries or CRLF changed: %q", got.text)
			}
		})
	}
}

func regressionPacketMaterials(diff string) map[string]any {
	return map[string]any{
		"objective":           "Review the change",
		"acceptance_criteria": "Assess the complete diff",
		"authority_contract":  "Review only",
		"delegated_diff":      diff,
		"validation_summary":  "Validation status unknown",
	}
}
