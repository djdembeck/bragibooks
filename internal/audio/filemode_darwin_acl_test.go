//go:build darwin

package audio

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDarwinSymlinkTrustACLPolicy(t *testing.T) {
	tests := []struct {
		name      string
		acl       string
		aclOnDir  bool
		wantTrust bool
	}{
		{name: "no ACL", wantTrust: true},
		{name: "deny-only write ACL", acl: "everyone deny write", wantTrust: true},
		{name: "inheritance-only write ACL", acl: "everyone allow write,file_inherit,directory_inherit,only_inherit", aclOnDir: true, wantTrust: true},
		{name: "untrusted parent write grant", acl: "everyone allow write", aclOnDir: true, wantTrust: false},
		{name: "untrusted write grant", acl: "everyone allow write", wantTrust: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("canonicalize fixture directory: %v", err)
			}
			if err := os.Chmod(root, 0o700); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(root, "source.m4a")
			if err := os.WriteFile(source, []byte("source"), 0o600); err != nil {
				t.Fatal(err)
			}
			aclTarget := source
			if tt.aclOnDir {
				aclTarget = root
			}
			if tt.acl != "" {
				if output, err := exec.Command("chmod", "+a", tt.acl, aclTarget).CombinedOutput(); err != nil {
					t.Fatalf("chmod +a %q: %v: %s", tt.acl, err, output)
				}
				t.Cleanup(func() { _ = exec.Command("chmod", "-N", aclTarget).Run() })
			}
			info, err := os.Stat(source)
			if err != nil {
				t.Fatal(err)
			}
			expected, ok := fileIdentity(source, info)
			if !ok {
				t.Fatal("source file identity is unavailable")
			}
			got, reason := trustedDarwinSymlinkTargetCheck(source, expected)
			if got != tt.wantTrust {
				t.Errorf("trustedDarwinSymlinkTarget() = %v, want %v (reason: %s)", got, tt.wantTrust, reason)
			}
		})
	}
}

func TestDarwinVolumeACLPolicy(t *testing.T) {
	buffer := make([]byte, 64)
	binary.LittleEndian.PutUint32(buffer[24:28], darwinVolumeACLFlag)
	state, ok := darwinVolumeACLStateFromAttributes(buffer, 36)
	if !ok || state != (darwinVolumeACLState{known: true}) {
		t.Fatalf("unsupported-volume state = %+v, %v; want known without ACL support", state, ok)
	}
	if !darwinVolumeACLAllows(state, false, false, false) {
		t.Fatal("known volume without ACL support should use mode-bit trust")
	}

	binary.LittleEndian.PutUint32(buffer[8:12], darwinVolumeACLFlag)
	state, ok = darwinVolumeACLStateFromAttributes(buffer, 36)
	if !ok || state != (darwinVolumeACLState{supported: true, known: true}) {
		t.Fatalf("supported-volume state = %+v, %v; want known ACL support", state, ok)
	}
	if darwinVolumeACLAllows(state, false, false, false) {
		t.Fatal("supported volume with unknown ACL state should fail closed")
	}
	if darwinVolumeACLAllows(state, true, true, false) {
		t.Fatal("supported volume with untrusted ACL should fail closed")
	}

	binary.LittleEndian.PutUint32(buffer[24:28], 0)
	if _, ok := darwinVolumeACLStateFromAttributes(buffer, 36); ok {
		t.Fatal("volume capability without a valid capability bit was accepted")
	}
	if _, ok := darwinVolumeACLStateFromAttributes(buffer, 35); ok {
		t.Fatal("truncated volume attributes were accepted")
	}
}
