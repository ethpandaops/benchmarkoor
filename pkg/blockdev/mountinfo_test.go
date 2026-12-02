package blockdev

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMountInfoFields(t *testing.T) {
	tests := []struct {
		name string
		data string
		want []MountEntry
	}{
		{
			name: "bind of a directory with one optional field",
			data: "100 1 8:1 /schelk /schelk rw,relatime master:1 - ext4 /dev/sda1 rw\n",
			want: []MountEntry{{
				ID: "100", ParentID: "1", MajMin: "8:1", Root: "/schelk", MountPoint: "/schelk",
				FSType: "ext4", Source: "/dev/sda1", SuperOptions: "rw",
			}},
		},
		{
			name: "whole filesystem with no optional fields",
			data: "201 100 253:0 / /schelk rw,noatime - ext4 /dev/mapper/bench_era rw\n",
			want: []MountEntry{{
				ID: "201", ParentID: "100", MajMin: "253:0", Root: "/", MountPoint: "/schelk",
				FSType: "ext4", Source: "/dev/mapper/bench_era", SuperOptions: "rw",
			}},
		},
		{
			name: "several optional fields",
			data: "36 35 98:0 /mnt1 /mnt2 rw,noatime shared:1 master:2 - ext3 /dev/root rw,errors=continue\n",
			want: []MountEntry{{
				ID: "36", ParentID: "35", MajMin: "98:0", Root: "/mnt1", MountPoint: "/mnt2",
				FSType: "ext3", Source: "/dev/root", SuperOptions: "rw,errors=continue",
			}},
		},
		{
			name: "octal escapes are decoded",
			data: `40 1 8:1 /a\040b /mnt/a\040b\011c\134d\043e rw - ext4 /dev/sda1 rw` + "\n",
			want: []MountEntry{{
				ID: "40", ParentID: "1", MajMin: "8:1", Root: "/a b", MountPoint: "/mnt/a b\tc\\d#e",
				FSType: "ext4", Source: "/dev/sda1", SuperOptions: "rw",
			}},
		},
		{
			name: "malformed lines are skipped",
			data: "garbage line\n" +
				"1 0 8:1 / / rw - ext4\n" +
				"1 0 8:1 / / rw shared:1 ext4 /dev/sda1 rw\n" +
				"\n" +
				"1 0 8:1 / / rw shared:1 - ext4 /dev/sda1 rw",
			want: []MountEntry{{
				ID: "1", ParentID: "0", MajMin: "8:1", Root: "/", MountPoint: "/",
				FSType: "ext4", Source: "/dev/sda1", SuperOptions: "rw",
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseMountInfo(tt.data))
		})
	}
}

func TestVisibleMountAt(t *testing.T) {
	root := MountEntry{ID: "1", ParentID: "0", Root: "/", MountPoint: "/"}
	base := MountEntry{ID: "100", ParentID: "1", Root: "/schelk", MountPoint: "/schelk"}
	volume := MountEntry{ID: "201", ParentID: "100", Root: "/", MountPoint: "/schelk"}
	over := MountEntry{ID: "300", ParentID: "201", Root: "/other", MountPoint: "/schelk"}
	child := MountEntry{ID: "400", ParentID: "201", Root: "/", MountPoint: "/schelk/sub"}

	// A volume at /mnt/bench/schelk and mounts over its ancestors.
	deepVolume := MountEntry{ID: "210", ParentID: "1", Root: "/", MountPoint: "/mnt/bench/schelk"}
	overParent := MountEntry{ID: "310", ParentID: "1", Root: "/elsewhere", MountPoint: "/mnt/bench"}
	volumeOnCover := MountEntry{ID: "211", ParentID: "310", Root: "/", MountPoint: "/mnt/bench/schelk"}
	sibling := MountEntry{ID: "320", ParentID: "1", Root: "/", MountPoint: "/mnt/other"}
	mnt := MountEntry{ID: "50", ParentID: "1", Root: "/", MountPoint: "/mnt"}
	volumeOnMnt := MountEntry{ID: "212", ParentID: "50", Root: "/", MountPoint: "/mnt/bench/schelk"}
	overMnt := MountEntry{ID: "60", ParentID: "50", Root: "/", MountPoint: "/mnt"}

	tests := []struct {
		name       string
		entries    []MountEntry
		mountPoint string // default /schelk
		want       *MountEntry
	}{
		{name: "nothing mounted there", entries: []MountEntry{root}, want: nil},
		{name: "single mount", entries: []MountEntry{root, base}, want: &base},
		{name: "stacked mount hides the one below", entries: []MountEntry{root, base, volume}, want: &volume},
		{name: "stacking follows parents, not line order", entries: []MountEntry{root, volume, base}, want: &volume},
		{name: "mount over the volume hides it", entries: []MountEntry{root, base, volume, over}, want: &over},
		{name: "mount below the mount point does not count", entries: []MountEntry{root, base, volume, child}, want: &volume},
		{
			name: "mount over an ancestor directory hides the volume", mountPoint: "/mnt/bench/schelk",
			entries: []MountEntry{root, deepVolume, overParent}, want: nil,
		},
		{
			name: "volume mounted after the ancestor mount is on top of it", mountPoint: "/mnt/bench/schelk",
			entries: []MountEntry{root, overParent, volumeOnCover}, want: &volumeOnCover,
		},
		{
			name: "mount over a sibling directory does not hide the volume", mountPoint: "/mnt/bench/schelk",
			entries: []MountEntry{root, deepVolume, sibling}, want: &deepVolume,
		},
		{
			name: "mount stacked on an ancestor mount hides the volume", mountPoint: "/mnt/bench/schelk",
			entries: []MountEntry{root, mnt, volumeOnMnt, overMnt}, want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mountPoint := tt.mountPoint
			if mountPoint == "" {
				mountPoint = "/schelk"
			}

			assert.Equal(t, tt.want, VisibleMountAt(tt.entries, mountPoint))
		})
	}
}

func TestFindDMDevice(t *testing.T) {
	sysfs := t.TempDir()

	addDM := func(kernel, name, dev string) {
		dir := filepath.Join(sysfs, "block", kernel)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "dm"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dm", "name"), []byte(name+"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dev"), []byte(dev+"\n"), 0o600))
	}

	addDM("dm-0", "other_era", "253:0")
	addDM("dm-3", "bench_era", "253:3")
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "block", "sda"), 0o755))
	// A dm device being removed: its directory is listed but its files are gone.
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "block", "dm-1"), 0o755))

	dev, ok, err := FindDMDevice(sysfs, "bench_era")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, DMDevice{Kernel: "dm-3", MajMin: "253:3"}, dev)

	_, ok, err = FindDMDevice(sysfs, "my_era")
	require.NoError(t, err)
	assert.False(t, ok, "no dm device has that name")

	// A dm device that is torn down reads EIO rather than ENOENT. Simulate an
	// unreadable name with a directory in its place, sorting before dm-3.
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "block", "dm-2", "dm", "name"), 0o755))

	dev, ok, err = FindDMDevice(sysfs, "bench_era")
	require.NoError(t, err, "an unreadable unrelated device does not hide the match")
	assert.True(t, ok)
	assert.Equal(t, DMDevice{Kernel: "dm-3", MajMin: "253:3"}, dev)

	_, ok, err = FindDMDevice(sysfs, "my_era")
	require.Error(t, err, "without a match, the unreadable device may have been it")
	assert.False(t, ok)

	_, _, err = FindDMDevice(filepath.Join(sysfs, "missing"), "bench_era")
	require.Error(t, err, "an unreadable sysfs is an error, not a missing device")
}
