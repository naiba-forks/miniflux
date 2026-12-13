package integration

import "testing"

func TestMergeInterestProfileAdditionsKeepsUserLines(t *testing.T) {
	profile := "- 想看：Go 和安全\n- 不想看：汽车"
	merged, added := mergeInterestProfileAdditions(profile, []string{"- 不想看：汽车", "- 不想看：求购帖", "- 不想看：求购帖"})
	if merged != profile+"\n- 不想看：求购帖" {
		t.Fatalf("merged profile = %q", merged)
	}
	if added != "- 不想看：求购帖" {
		t.Fatalf("added lines = %q, want only the new line once", added)
	}

	unchanged, none := mergeInterestProfileAdditions(profile, nil)
	if unchanged != profile || none != "" {
		t.Fatalf("without additions the profile must stay unchanged, got %q and %q", unchanged, none)
	}
}
