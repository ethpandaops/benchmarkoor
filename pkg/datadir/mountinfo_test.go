package datadir

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseMountInfo(t *testing.T) {
	tests := []struct {
		name string
		data string
		want []mountInfoEntry
	}{
		{
			name: "bind of a directory with one optional field",
			data: "100 1 8:1 /schelk /schelk rw,relatime master:1 - ext4 /dev/sda1 rw\n",
			want: []mountInfoEntry{{
				ID: "100", ParentID: "1", MajMin: "8:1", Root: "/schelk", MountPoint: "/schelk",
				FSType: "ext4", Source: "/dev/sda1",
			}},
		},
		{
			name: "whole filesystem with no optional fields",
			data: "201 100 253:0 / /schelk rw,noatime - ext4 /dev/mapper/bench_era rw\n",
			want: []mountInfoEntry{{
				ID: "201", ParentID: "100", MajMin: "253:0", Root: "/", MountPoint: "/schelk",
				FSType: "ext4", Source: "/dev/mapper/bench_era",
			}},
		},
		{
			name: "several optional fields",
			data: "36 35 98:0 /mnt1 /mnt2 rw,noatime shared:1 master:2 - ext3 /dev/root rw,errors=continue\n",
			want: []mountInfoEntry{{
				ID: "36", ParentID: "35", MajMin: "98:0", Root: "/mnt1", MountPoint: "/mnt2",
				FSType: "ext3", Source: "/dev/root",
			}},
		},
		{
			name: "octal escapes are decoded",
			data: `40 1 8:1 /a\040b /mnt/a\040b\011c\134d\043e rw - ext4 /dev/sda1 rw` + "\n",
			want: []mountInfoEntry{{
				ID: "40", ParentID: "1", MajMin: "8:1", Root: "/a b", MountPoint: "/mnt/a b\tc\\d#e",
				FSType: "ext4", Source: "/dev/sda1",
			}},
		},
		{
			name: "malformed lines are skipped",
			data: "garbage line\n" +
				"1 0 8:1 / / rw - ext4\n" +
				"1 0 8:1 / / rw shared:1 ext4 /dev/sda1 rw\n" +
				"\n" +
				"1 0 8:1 / / rw shared:1 - ext4 /dev/sda1 rw",
			want: []mountInfoEntry{{
				ID: "1", ParentID: "0", MajMin: "8:1", Root: "/", MountPoint: "/",
				FSType: "ext4", Source: "/dev/sda1",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseMountInfo(tt.data))
		})
	}
}

func TestTopMountAt(t *testing.T) {
	root := mountInfoEntry{ID: "1", ParentID: "0", Root: "/", MountPoint: "/"}
	base := mountInfoEntry{ID: "100", ParentID: "1", Root: "/schelk", MountPoint: "/schelk"}
	volume := mountInfoEntry{ID: "201", ParentID: "100", Root: "/", MountPoint: "/schelk"}
	over := mountInfoEntry{ID: "300", ParentID: "201", Root: "/other", MountPoint: "/schelk"}
	child := mountInfoEntry{ID: "400", ParentID: "201", Root: "/", MountPoint: "/schelk/sub"}

	tests := []struct {
		name    string
		entries []mountInfoEntry
		want    *mountInfoEntry
	}{
		{name: "nothing mounted there", entries: []mountInfoEntry{root}, want: nil},
		{name: "single mount", entries: []mountInfoEntry{root, base}, want: &base},
		{name: "stacked mount hides the one below", entries: []mountInfoEntry{root, base, volume}, want: &volume},
		{name: "stacking follows parents, not line order", entries: []mountInfoEntry{root, volume, base}, want: &volume},
		{name: "mount over the volume hides it", entries: []mountInfoEntry{root, base, volume, over}, want: &over},
		{name: "mount below the mount point does not count", entries: []mountInfoEntry{root, base, volume, child}, want: &volume},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, topMountAt(tt.entries, "/schelk"))
		})
	}
}
