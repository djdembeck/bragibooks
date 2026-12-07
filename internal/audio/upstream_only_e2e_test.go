package audio_test

import (
	"encoding/json"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
)

func TestUpstreamOnlyPolicies(t *testing.T) {
	subtitle := "A Subtitle"
	m := audio.SuppliedMetadata{
		Title:     "Bikini Days",
		Subtitle:  &subtitle,
		Authors:   []string{"Author A"},
		Narrators: []string{"Narrator N"},
		Year:      new(2020),
	}

	p := audio.UpstreamOnlyPolicies(m)
	if p.Title != "write" {
		t.Errorf("title = %q, want write", p.Title)
	}
	if p.Subtitle != "write" {
		t.Errorf("subtitle = %q, want write", p.Subtitle)
	}
	if p.Authors != "write" {
		t.Errorf("authors = %q, want write", p.Authors)
	}
	if p.Narrators != "write" {
		t.Errorf("narrators = %q, want write", p.Narrators)
	}
	if p.Year != "write" {
		t.Errorf("year = %q, want write", p.Year)
	}
	if p.Series != "clear" {
		t.Errorf("series = %q, want clear (no series in metadata)", p.Series)
	}
	if p.Description != "clear" {
		t.Errorf("description = %q, want clear", p.Description)
	}

	// Now without subtitle
	m2 := audio.SuppliedMetadata{
		Title:   "Bikini Days",
		Authors: []string{"Author A"},
	}
	p2 := audio.UpstreamOnlyPolicies(m2)
	if p2.Subtitle != "clear" {
		t.Errorf("subtitle (nil) = %q, want clear", p2.Subtitle)
	}
	if p2.Title != "write" {
		t.Errorf("title = %q, want write", p2.Title)
	}

	// Blank subtitle string
	blank := ""
	m3 := audio.SuppliedMetadata{
		Title:    "Bikini Days",
		Subtitle: &blank,
	}
	p3 := audio.UpstreamOnlyPolicies(m3)
	if p3.Subtitle != "clear" {
		t.Errorf("subtitle (blank) = %q, want clear", p3.Subtitle)
	}

	t.Log("UpstreamOnlyPolicies test passed")
}

func TestJobFileJSON(t *testing.T) {
	jf := audio.JobFile{
		SchemaVersion: 1,
		Inputs:        []string{"/tmp/a.m4b"},
		InputSupplied: audio.SuppliedMetadata{Title: "T"},
		OutputRoot:    "/tmp/out",
		PathFormat:    "{title}",
		Policies: audio.WritePolicies{
			Title:    "write",
			Subtitle: "clear",
		},
		ExtraAtoms: "clear",
	}

	data, err := audio.JobFileJSON(jf)
	if err != nil {
		t.Fatal(err)
	}

	var m map[string]any
	json.Unmarshal(data, &m)

	if m["extra_atoms"] != "clear" {
		t.Errorf("extra_atoms = %v, want clear", m["extra_atoms"])
	}

	if m["subtitle"] != "clear" {
		t.Errorf("subtitle = %v, want clear", m["subtitle"])
	}

	t.Log("JobFile JSON test passed")
}
