package cli

import "testing"

func TestMatchProject_IDOrSlug(t *testing.T) {
	ps := []projectRef{
		{ID: "0fbf634b-6ab0-45d3-ac05-4bb65adcc2e7", Name: "A", Slug: "alpha"},
		{ID: "11111111-2222-3333-4444-555555555555", Name: "B", Slug: "beta"},
	}
	for _, target := range []string{"beta", "11111111-2222-3333-4444-555555555555"} {
		p, err := matchProject(ps, target)
		if err != nil || p.ID != "11111111-2222-3333-4444-555555555555" {
			t.Fatalf("%s: got %+v, %v", target, p, err)
		}
	}
	if _, err := matchProject(ps, "gamma"); err == nil {
		t.Fatal("unknown project: want an error")
	}
}
