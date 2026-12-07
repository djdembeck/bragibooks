package audio

import (
	"strings"
	"testing"
)

// TestMain installs the engine's verified path-token vocabulary (the real
// startup path does this from --capabilities): validation is
// capability-driven, so the suite needs the engine's token set, which
// includes the {asin} and {release_id} tokens (resolver "2"), supplied {metadata_id} (resolver "3").
func TestMain(m *testing.M) {
	SetPathFormatTokens([]string{
		"author", "authors", "narrator", "narrators", "title", "subtitle",
		"series_name", "series_position", "year", "genre", "metadata_id", "book_id",
		"asin", "release_id",
	})
	m.Run()
}

func TestValidatePathFormat(t *testing.T) {
	tests := []struct {
		name      string
		template  string
		wantErrFr string // non-empty: error must contain this
	}{
		{name: "clean scheme", template: "{author}/{title}"},
		{name: "forbidden colon", template: "{title}:x", wantErrFr: `path text cannot contain ":"`},
		{name: "forbidden angle bracket", template: "{title}/x<>y", wantErrFr: `path text cannot contain "<"`},
		{name: "forbidden backslash", template: `{title}\vol`, wantErrFr: `path text cannot contain "\\"`},
		{name: "reserved con", template: "con", wantErrFr: `reserved device name`},
		{name: "reserved com1 with extension", template: "Com1.txt", wantErrFr: `reserved device name`},
		{name: "reserved check ignores mixed case and dot", template: "{title}/{author}/computer", wantErrFr: ``},
		{name: "reserved base name with space before dot", template: "con .txt", wantErrFr: `reserved device name`},
		{name: "reserved base name with NEL before extension", template: "con\u0085.txt", wantErrFr: `reserved device name`},
		{name: "reserved base name with ideographic space", template: "con\u3000.txt", wantErrFr: `reserved device name`},
		// U+FEFF is not whitespace per unicode.IsSpace, so the base name
		// stays "con\uFEFF" and is not reserved — mirrors the client set.
		// It still fails the no-placeholder check, which is expected.
		{name: "FEFF is not trimmed", template: "con\uFEFF.txt", wantErrFr: "must include at least one placeholder"},
		{name: "empty template", template: "", wantErrFr: "produces no path elements"},
		{name: "separators only", template: "///", wantErrFr: "produces no path elements"},
		{name: "whitespace only", template: "  / ", wantErrFr: "produces no path elements"},
		{name: "year scheme is valid (warnings are UI-only)", template: "{author}/{year}"},
		{name: "unicode text allowed", template: "{author}/.Grüße mídia"},
		// A closed brace is a token expression, so even a unicode "name" the
		// engine does not know is an unsupported token, not literal text.
		{name: "closed unicode brace is an unsupported token", template: "{author}/{.Grüße}", wantErrFr: `unsupported token {.Grüße}`},
		// E0: a closed brace expression the engine does not know is rejected
		// by the engine's parser, so it must be rejected here too.
		{name: "unsupported token rejected", template: "{isbn}", wantErrFr: `unsupported token {isbn}`},
		{name: "unsupported token mid-scheme", template: "{author}/{isbn}/{title}", wantErrFr: `unsupported token {isbn}`},
		// A token the engine knows stays valid.
		{name: "known token accepted", template: "{author}/{title}/{book_id}"},
		// The {asin} and {release_id} tokens (resolver "2"), supplied {metadata_id} (resolver "3") are supported.
		{name: "asin token accepted", template: "{asin}"},
		{name: "release_id token accepted", template: "{title}/{release_id}"},
		// An UNCLOSED brace is literal text (the legacy pass-through), not a
		// token: no E0, only the placeholder/element rules apply.
		{name: "unclosed brace is literal text", template: "vol {x", wantErrFr: "must include at least one placeholder"},
		{name: "control char forbidden", template: "{title}/a\x07b", wantErrFr: `path text cannot contain U+0007`},
		// E1/E2 boundary on control-only segments: "\t" is a unicode.IsSpace
		// rune, so trimming empties the segment and no element survives;
		// "\x07" is not, so the segment survives trimming and E2 fires.
		{name: "tab-only segment trims to empty (E1)", template: "\t", wantErrFr: "produces no path elements"},
		{name: "BEL-only segment survives trim (E2)", template: "\x07", wantErrFr: `path text cannot contain U+0007`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePathFormat(tt.template)
			if tt.wantErrFr == "" {
				if err != nil {
					t.Fatalf("ValidatePathFormat(%q) = %v, want nil", tt.template, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidatePathFormat(%q) = nil, want error containing %q", tt.template, tt.wantErrFr)
			}
			if !strings.Contains(err.Error(), tt.wantErrFr) {
				t.Fatalf("ValidatePathFormat(%q) = %q, want error containing %q", tt.template, err, tt.wantErrFr)
			}
		})
	}
}

func TestValidateRelativePathFormat(t *testing.T) {
	tests := []struct {
		name      string
		template  string
		wantErrFr string // non-empty: error must contain this
	}{
		{name: "relative scheme passes", template: "Genre/{title}"},
		{name: "relative multi-segment scheme passes", template: "{author}/{title}"},
		{name: "absolute scheme", template: "/abs/{title}", wantErrFr: "must not start with '/'"},
		{name: "rooted traversal", template: "../x/{title}", wantErrFr: "'..' path segment"},
		{name: "mid-segment traversal", template: "a/../../b/{title}", wantErrFr: "'..' path segment"},
		// Traversal is checked on the TRIMMED segment (the same trimming the
		// path-side segment rules apply), so whitespace padding cannot dress
		// up a ".." segment and slip past the raw-text comparison.
		{name: "whitespace-padded traversal segment", template: " .. /{title}", wantErrFr: "'..' path segment"},
		{name: "tab and vertical tab pad traversal segment", template: "\t..\v/{title}", wantErrFr: "'..' path segment"},
		{name: "ideographic space pads traversal segment", template: "\u3000..\u3000/{title}", wantErrFr: "'..' path segment"},
		{name: "mixed valid and padded-traversal segments", template: "Genre/{title} / .. /season", wantErrFr: "'..' path segment"},
		{name: "padded dot dot with text is not traversal", template: "{title}/ ..x/{author}", wantErrFr: ""},
		{name: "dotdot as literal text is fine", template: "{title}/fd..{author}", wantErrFr: ""},
		// Delegation: token/character rules of ValidatePathFormat must still
		// apply through the relative wrapper.
		{name: "no placeholder", template: "plain", wantErrFr: "must include at least one placeholder"},
		{name: "illegal char", template: "{title}:x", wantErrFr: `path text cannot contain ":"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRelativePathFormat(tt.template)
			if tt.wantErrFr == "" {
				if err != nil {
					t.Fatalf("ValidateRelativePathFormat(%q) = %v, want nil", tt.template, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateRelativePathFormat(%q) = nil, want error containing %q", tt.template, tt.wantErrFr)
			}
			if !strings.Contains(err.Error(), tt.wantErrFr) {
				t.Fatalf("ValidateRelativePathFormat(%q) = %q, want error containing %q", tt.template, err, tt.wantErrFr)
			}
		})
	}
}

// TestSetPathFormatTokensConcurrentExercises reads and republishes the token
// registry simultaneously: a partially built map read mid-replacement would
// race a concurrent map write (fatal), which -race surfaces as a data race.
func TestSetPathFormatTokensConcurrentExercises(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			SetPathFormatTokens([]string{"author", "title", "book_id"})
		}
	}()
	for i := 0; i < 2000; i++ {
		if err := ValidatePathFormat("{author}/{title}"); err != nil {
			t.Fatalf("concurrent validation: %v", err)
		}
	}
	<-done
	// The stress republished a reduced vocabulary; restore the full set so
	// later tests in the package see the same registry TestMain installed.
	SetPathFormatTokens([]string{
		"author", "authors", "narrator", "narrators", "title", "subtitle",
		"series_name", "series_position", "year", "genre", "metadata_id", "book_id",
		"asin", "release_id",
	})
}

// TestAdvancedPathSchemesValid asserts that the advanced multi-token
// structures from #71 (series name + position + title + subtitle + year in
// the same segment, repeated across segments) are accepted at save time.
// The #71 series-drop was in the resolver, which is engine-owned: no test in
// this repo exercises path resolution, so these assertions cover the
// Go-side save contract only.
func TestAdvancedPathSchemesValid(t *testing.T) {
	schemes := []string{
		// #71 structure with the colon replaced by a space: colons are
		// rejected in literal path text on the Linux+Windows union.
		"{author}/{series_name} {series_position} - {title} {subtitle} ({year})/{author} - {series_name} {series_position} - {title} {subtitle} ({year})",
		// Series segment first, bare author/title second.
		"{series_name} {series_position}/{author}/{title}",
		// Subtitle as the distinguishing token.
		"{author}/{title} - {subtitle} ({year})",
		// Genre and metadata id in the structure.
		"{genre}/{series_name} {series_position}/{title} {metadata_id}",
		// Deep nesting with a literal archive segment.
		"archive/{year}/{author}/{title}",
	}
	for _, s := range schemes {
		if err := ValidateRelativePathFormat(s); err != nil {
			t.Errorf("ValidateRelativePathFormat(%q) = %v, want nil", s, err)
		}
	}
	// The ORIGINAL #71 template carries a colon in "title: subtitle"; on the
	// Linux+Windows character union it must be refused at save time, with the
	// colon named as the offender.
	original := "{author}/{series_name} {series_position} - {title}: {subtitle} ({year})/{author} - {series_name} {series_position} - {title}: {subtitle} ({year})"
	if err := ValidateRelativePathFormat(original); err == nil {
		t.Fatalf("ValidateRelativePathFormat(%q) = nil, want the colon refused", original)
	} else if !strings.Contains(err.Error(), `path text cannot contain ":"`) {
		t.Fatalf("ValidateRelativePathFormat(%q) = %q, want the colon named", original, err.Error())
	}
}

// TestNormalizeEnginePathFormatAdvanced pins the trailing-.m4b strip on
// advanced structures: only the last segment's suffix is removed, and a
// stored format that already ends in .m4b must not gain a second one when
// the engine appends its own (a live --job-preview probe showed a double
// .m4b when the stored format is passed un-normalized).
func TestNormalizeEnginePathFormatAdvanced(t *testing.T) {
	tests := []struct{ in, want string }{
		{
			in:   "{author}/{series_name} {series_position} - {title} {subtitle} ({year})/{author} - {series_name} {series_position} - {title} {subtitle} ({year}).m4b",
			want: "{author}/{series_name} {series_position} - {title} {subtitle} ({year})/{author} - {series_name} {series_position} - {title} {subtitle} ({year})",
		},
		{
			in:   "{author}/{title}.m4b",
			want: "{author}/{title}",
		},
		// A literal .m4b in a MIDDLE segment is untouched.
		{
			in:   "archive.m4b/{title}",
			want: "archive.m4b/{title}",
		},
		// No suffix: unchanged.
		{
			in:   "{author}/{title}",
			want: "{author}/{title}",
		},
		// Mixed-case suffix: the strip is case-insensitive, so ".M4B" is
		// removed exactly like lowercase ".m4b".
		{
			in:   "{author}/{title}.M4B",
			want: "{author}/{title}",
		},
		// A mixed-case suffix in a MIDDLE segment is untouched.
		{
			in:   "archive.M4B/{title}",
			want: "archive.M4B/{title}",
		},
	}
	for _, tt := range tests {
		if got := NormalizeEnginePathFormat(tt.in); got != tt.want {
			t.Errorf("NormalizeEnginePathFormat(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
