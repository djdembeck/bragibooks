//go:build !windows

package audio

import (
	"os"
	"syscall"
	"testing"
	"time"
)

type ownerTrustFileInfo struct {
	mode os.FileMode
	uid  uint32
}

func (ownerTrustFileInfo) Name() string        { return "" }
func (ownerTrustFileInfo) Size() int64         { return 0 }
func (ownerTrustFileInfo) ModTime() time.Time  { return time.Time{} }
func (ownerTrustFileInfo) IsDir() bool         { return false }
func (f ownerTrustFileInfo) Mode() os.FileMode { return f.mode }
func (f ownerTrustFileInfo) Sys() any          { return &syscall.Stat_t{Uid: f.uid} }

func TestHasUntrustedOwnerWrite(t *testing.T) {
	currentUID := uint32(syscall.Geteuid())
	otherUID := currentUID + 1
	if otherUID == 0 {
		otherUID = 1
	}
	tests := []struct {
		name string
		mode os.FileMode
		uid  uint32
		want bool
	}{
		{name: "current owner", mode: 0o600, uid: currentUID, want: false},
		{name: "root owner", mode: 0o600, uid: 0, want: false},
		{name: "other writable owner", mode: 0o600, uid: otherUID, want: true},
		{name: "other read-only owner", mode: 0o400, uid: otherUID, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasUntrustedOwnerWrite(ownerTrustFileInfo{mode: tt.mode, uid: tt.uid}); got != tt.want {
				t.Fatalf("hasUntrustedOwnerWrite() = %v, want %v", got, tt.want)
			}
		})
	}
}
