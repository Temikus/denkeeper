package skill

import "testing"

// LoadDir keeps two files that define one name, so an override must replace
// both: a stale duplicate left in the list would still match and be indexed.
func TestApplyOverrides_ReplacesEveryEntryOfTheName(t *testing.T) {
	live := []Skill{
		{Name: "review", Body: "flat copy", Source: "review.md"},
		{Name: "other", Body: "untouched"},
		{Name: "review", Body: "directory copy", Source: "review/SKILL.md"},
	}
	got, err := ApplyOverrides(live, []Override{{Name: "review", Payload: "+++\nname = \"review\"\n+++\ncandidate"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "review" || got[0].Body != "candidate" || got[0].Source != "review.md" || got[1].Name != "other" {
		t.Fatalf("got %+v, want the candidate in the first copy's place and the second copy gone", got)
	}
	if live[2].Body != "directory copy" {
		t.Errorf("live list was modified: %+v", live)
	}

	removed, err := ApplyOverrides(live, []Override{{Name: "review"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0].Name != "other" {
		t.Errorf("removal left %+v, want only other", removed)
	}
}
