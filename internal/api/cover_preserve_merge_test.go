package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/bragibooks/bragibooks/internal/audio"
)

// TestBuildEngineJobCoverPreserveDegradesWhenNotNativeCopy guards the engine
// contract for the "preserve" cover policy: the pinned engine honors it only
// on a single natively-copyable input file, and rejects the whole job with
// "cover policy 'preserve' requires a single natively-copyable input file"
// on a multi-file merge or a single transcode. A settings selection that
// leaves cover unselected freezes "preserve" for every job, so emitting it
// verbatim made every multi-file merge fail.
func TestBuildEngineJobCoverPreserveDegradesWhenNotNativeCopy(t *testing.T) {
	coverFile := filepath.Join(t.TempDir(), "captured-cover.jpg")
	if err := os.WriteFile(coverFile, []byte("jpeg"), 0o644); err != nil {
		t.Fatalf("write cover: %v", err)
	}

	mergeInputs := make([]string, 49)
	for i := range mergeInputs {
		mergeInputs[i] = fmt.Sprintf("/data/book/track%02d.mp3", i+1)
	}

	cases := []struct {
		name   string
		inputs []string
		want   string
	}{
		// The reported failure: a folder of mp3s under cover art off.
		{"multi-file merge", mergeInputs, `"clear"`},
		// A single input that transcodes is not natively copyable either.
		{"single transcode input", []string{"/data/book/track.mp3"}, `"clear"`},
		// A single m4a/m4b is copied byte-for-byte, so preserve is honorable.
		{"single m4a copy", []string{"/data/book/Book.m4a"}, `"preserve"`},
		{"single m4b copy", []string{"/data/book/BOOK.M4B"}, `"preserve"`},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap := BookSnapshot{BookID: 573, Title: "Book", Authors: []string{"Author"}, CoverFile: coverFile}
			sel := &WriteSelection{
				Fields:   []string{"title"},
				Cover:    audio.WritePolicyValuePreserve,
				Chapters: audio.ChaptersPolicyValueWrite,
			}
			jf, staged, err := buildEngineJob(context.Background(), jobArgs{SrcPaths: c.inputs, Snapshot: &snapshotJSON{Selection: sel}}, "job-573", snap, t.TempDir(), "{title}")
			if err != nil {
				t.Fatalf("buildEngineJob: %v", err)
			}
			if string(jf.Cover) != c.want {
				t.Fatalf("cover = %s, want %s for %d input(s)", jf.Cover, c.want, len(c.inputs))
			}
			// A degraded preserve must embed nothing: "cover art off" is
			// never silently promoted to the write policy's captured cover.
			if staged != "" {
				t.Fatalf("staged cover = %q, want none", staged)
			}
		})
	}
}
