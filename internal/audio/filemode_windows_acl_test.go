//go:build windows

package audio

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsACLTrustPolicy(t *testing.T) {
	user, err := windows.StringToSid("S-1-5-21-1-2-3-1000")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		sddl      string
		wantTrust bool
	}{
		{name: "deny-only write grant", sddl: "O:SYD:(D;;GW;;;WD)", wantTrust: true},
		{name: "inherit-only write grant", sddl: "O:SYD:(A;OICIIO;GW;;;WD)", wantTrust: true},
		{name: "untrusted parent write grant", sddl: "O:SYD:(A;;GW;;;WD)", wantTrust: false},
		{name: "trusted system write grant", sddl: "O:SYD:(A;;GW;;;SY)", wantTrust: true},
		{name: "untrusted owner", sddl: "O:BUD:(A;;GR;;;WD)", wantTrust: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tt.sddl)
			if err != nil {
				t.Fatalf("parse SDDL: %v", err)
			}
			owner, _, err := sd.Owner()
			if err != nil {
				t.Fatalf("read SDDL owner: %v", err)
			}
			acl, _, err := sd.DACL()
			if err != nil {
				t.Fatalf("read SDDL DACL: %v", err)
			}
			if got := trustedWindowsACLPolicy(owner, acl, user); got != tt.wantTrust {
				t.Errorf("trustedWindowsACLPolicy() = %v, want %v", got, tt.wantTrust)
			}
		})
	}
}
