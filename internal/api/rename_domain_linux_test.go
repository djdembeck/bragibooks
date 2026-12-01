//go:build linux

package api

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestProvesSameRenameDomain(t *testing.T) {
	const mntID = uint64(42)
	const (
		tmpfs = int64(unix.TMPFS_MAGIC)
		xfs   = int64(unix.XFS_SUPER_MAGIC)
		ext4  = int64(unix.EXT4_SUPER_MAGIC)
		btrfs = int64(unix.BTRFS_SUPER_MAGIC)
	)

	type probe struct {
		id  uint64
		typ int64
	}

	cases := []struct {
		name string
		src  probe
		dst  probe
		want bool
	}{
		{
			name: "tmpfs shares a proven rename domain",
			src:  probe{mntID, tmpfs},
			dst:  probe{mntID, tmpfs},
			want: true,
		},
		{
			name: "ext4 directory policies may restrict rename",
			src:  probe{mntID, ext4},
			dst:  probe{mntID, ext4},
			want: false,
		},
		{
			name: "XFS directory policies may restrict rename",
			src:  probe{mntID, xfs},
			dst:  probe{mntID, xfs},
			want: false,
		},
		{
			name: "btrfs subvolumes may restrict rename",
			src:  probe{mntID, btrfs},
			dst:  probe{mntID, btrfs},
			want: false,
		},
		{
			name: "tmpfs on separate mounts is not one rename domain",
			src:  probe{mntID, tmpfs},
			dst:  probe{mntID + 1, tmpfs},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := provesSameRenameDomain(tc.src.id, tc.dst.id, tc.src.typ, tc.dst.typ); got != tc.want {
				t.Fatalf("provesSameRenameDomain(id %d, type %d; id %d, type %d) = %v, want %v",
					tc.src.id, tc.src.typ, tc.dst.id, tc.dst.typ, got, tc.want)
			}
		})
	}
}

func TestProvesSameRenameDomainProbeFailure(t *testing.T) {
	// A path the probes cannot read (no such file) must not be positively
	// classified: the caller falls back to digest capture.
	if sameRenameDomain("/nonexistent/bragi-rename-domain-src", "/nonexistent/bragi-rename-domain-dst") {
		t.Fatal("unprobeable paths must not prove a same rename domain")
	}
}
