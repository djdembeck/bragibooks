//go:build !windows

package audio

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type ownerTrustFileInfo struct {
	mode          os.FileMode
	uid           uint32
	statAvailable bool
}

func (ownerTrustFileInfo) Name() string        { return "" }
func (ownerTrustFileInfo) Size() int64         { return 0 }
func (ownerTrustFileInfo) ModTime() time.Time  { return time.Time{} }
func (ownerTrustFileInfo) IsDir() bool         { return false }
func (f ownerTrustFileInfo) Mode() os.FileMode { return f.mode }
func (f ownerTrustFileInfo) Sys() any {
	if !f.statAvailable {
		return nil
	}
	return &syscall.Stat_t{Uid: f.uid}
}

func TestHasUntrustedOwner(t *testing.T) {
	currentUID := uint32(syscall.Geteuid())
	otherUID := currentUID + 1
	if otherUID == 0 {
		otherUID = 1
	}
	tests := []struct {
		name          string
		mode          os.FileMode
		uid           uint32
		statAvailable bool
		want          bool
	}{
		{name: "current owner", mode: 0o600, uid: currentUID, statAvailable: true, want: false},
		{name: "root owner", mode: 0o600, uid: 0, statAvailable: true, want: false},
		{name: "other writable owner", mode: 0o600, uid: otherUID, statAvailable: true, want: true},
		{name: "other read-only owner", mode: 0o400, uid: otherUID, statAvailable: true, want: true},
		{name: "ownership unavailable", mode: 0o400, statAvailable: false, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := ownerTrustFileInfo{mode: tt.mode, uid: tt.uid, statAvailable: tt.statAvailable}
			if got := hasUntrustedOwner(info); got != tt.want {
				t.Fatalf("hasUntrustedOwner() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFileModeSymlinkTrustFailureKeepsProcessedCopy(t *testing.T) {
	proc, _ := newFileModeProcessor(t, "symlink")
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "a.m4a")
	if err := os.WriteFile(src, []byte("source-bytes"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	currentUID := uint32(syscall.Geteuid())
	foreignUID := currentUID + 1
	if foreignUID == 0 {
		foreignUID = 1
	}
	untrustedOwner := ownerIsUntrusted(foreignUID, currentUID)
	if !untrustedOwner {
		t.Fatal("test owner must be untrusted")
	}

	jf := jobFileForRunTest()
	jf.Inputs = []string{src}
	root := t.TempDir()
	jf.OutputRoot = root
	res, err := proc.RunJob(context.Background(), "filemode-untrusted-owner", jf, JobRunOptions{
		OutputRoot:    root,
		Identity:      EngineIdentity{SchemaVersion: JobSchemaVersion, ResolverVersion: PinnedEngineResolverVersion},
		SourceRoots:   []string{srcDir},
		fileModeHooks: fileModeHooks{symlinkTargetTrusted: func(string, fileID) bool { return !untrustedOwner }},
	})
	if err != nil {
		t.Fatalf("RunJob: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "source path is not proven safe") {
		t.Fatalf("warnings = %v; want the untrusted-owner copy fallback", res.Warnings)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("source %s gone after fallback: %v", src, err)
	}
	outputInfo, err := os.Lstat(res.PrimaryOutput)
	if err != nil {
		t.Fatalf("lstat output: %v", err)
	}
	if outputInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("output %s is a symlink, want the processed copy", res.PrimaryOutput)
	}
	if got := readBytes(t, res.PrimaryOutput); string(got) != "book" {
		t.Errorf("output bytes = %q, want the processed copy", got)
	}
}
