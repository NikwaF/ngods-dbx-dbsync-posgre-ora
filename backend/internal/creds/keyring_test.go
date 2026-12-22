package creds

import "testing"

func TestTargetNameAndValidation(t *testing.T) {
	if got := TargetName("ws-123"); got != "io.ngods.dbsync/ws-123" {
		t.Fatalf("unexpected target name: %q", got)
	}
	if err := Set("", "secret"); err == nil {
		t.Fatalf("expected error for empty workspaceId on Set")
	}
	if _, _, err := Get(""); err == nil {
		t.Fatalf("expected error for empty workspaceId on Get")
	}
	if _, err := Exists(""); err == nil {
		t.Fatalf("expected error for empty workspaceId on Exists")
	}
	if err := Delete(""); err == nil {
		t.Fatalf("expected error for empty workspaceId on Delete")
	}
}
