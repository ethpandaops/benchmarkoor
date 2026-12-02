package blockdev

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// MountEntry is one line of /proc/<pid>/mountinfo.
type MountEntry struct {
	// ID and ParentID link a mount to the mount it is attached to. A mount
	// stacked on another at the same mount point has the lower one as parent.
	ID       string
	ParentID string
	// MajMin is the "major:minor" number of the device that holds the
	// filesystem. Source is only how the mount named that device.
	MajMin string
	// Root is the directory of the filesystem that the mount shows: "/" for
	// a whole filesystem, the directory for a bind of a directory.
	Root         string
	MountPoint   string
	FSType       string
	Source       string
	SuperOptions string
}

// SuperOption returns the value of key in the superblock options, e.g. the
// "upperdir" of an overlay mount.
func (m MountEntry) SuperOption(key string) string {
	for opt := range strings.SplitSeq(m.SuperOptions, ",") {
		if value, ok := strings.CutPrefix(opt, key+"="); ok {
			return value
		}
	}

	return ""
}

// ReadMountInfo reads and parses a mountinfo file.
func ReadMountInfo(path string) ([]MountEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	return ParseMountInfo(string(data)), nil
}

// ParseMountInfo parses the mountinfo format:
//
//	36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
//
// The optional fields end at the "-" separator. Malformed lines are skipped.
func ParseMountInfo(data string) []MountEntry {
	lines := strings.Split(data, "\n")
	entries := make([]MountEntry, 0, len(lines))

	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}

		sep := -1

		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i

				break
			}
		}

		if sep < 0 || sep+3 >= len(fields) {
			continue
		}

		entries = append(entries, MountEntry{
			ID:           fields[0],
			ParentID:     fields[1],
			MajMin:       fields[2],
			Root:         unescapeMountField(fields[3]),
			MountPoint:   unescapeMountField(fields[4]),
			FSType:       fields[sep+1],
			Source:       unescapeMountField(fields[sep+2]),
			SuperOptions: fields[sep+3],
		})
	}

	return entries
}

// findMount returns the mount of the device majMin. A device can be mounted
// more than once (bind mounts), and every entry has the same type and source.
func findMount(entries []MountEntry, majMin string) *MountEntry {
	for i := range entries {
		if entries[i].MajMin == majMin {
			return &entries[i]
		}
	}

	return nil
}

// VisibleMountAt returns the mount that a path lookup of mountPoint reaches,
// or nil when none of the mounts at mountPoint is reachable. Mounts can stack
// on one mount point, e.g. a filesystem propagated over a container's bind of
// the bare directory: only the top of the stack is visible. A mount is also
// hidden when a mount over one of its ancestor directories covers the path to
// it, even though mountinfo still lists it.
func VisibleMountAt(entries []MountEntry, mountPoint string) *MountEntry {
	for i := range entries {
		m := &entries[i]
		if m.MountPoint == mountPoint && reachable(entries, m) {
			return m
		}
	}

	return nil
}

// reachable reports whether path lookup reaches mount m: walking from m up
// its parents, no mount is stacked on a mount of the chain, and no other mount
// on a parent covers a directory between that parent and its child in the
// chain. A parent that mountinfo does not list (the root of the namespace, or
// a mount outside a chroot) ends the walk.
func reachable(entries []MountEntry, m *MountEntry) bool {
	// child is the mount of the chain stacked on or below m; it is how the
	// lookup gets past m, so it does not hide anything.
	child := ""

	for range entries {
		if coveredAt(entries, m, child) {
			return false
		}

		parent := mountByID(entries, m.ParentID)
		if parent == nil || parent.ID == m.ID {
			return true
		}

		hidden := slices.ContainsFunc(entries, func(e MountEntry) bool {
			return e.ID != m.ID && e.ParentID == parent.ID && e.MountPoint != parent.MountPoint &&
				isStrictAncestor(e.MountPoint, m.MountPoint)
		})
		if hidden {
			return false
		}

		child, m = m.ID, parent
	}

	// The parent links form a cycle, which a real mount table does not.
	return false
}

// coveredAt reports whether a mount other than m and exceptID is stacked on m
// at its mount point.
func coveredAt(entries []MountEntry, m *MountEntry, exceptID string) bool {
	return slices.ContainsFunc(entries, func(e MountEntry) bool {
		return e.MountPoint == m.MountPoint && e.ParentID == m.ID && e.ID != m.ID && e.ID != exceptID
	})
}

func mountByID(entries []MountEntry, id string) *MountEntry {
	for i := range entries {
		if entries[i].ID == id {
			return &entries[i]
		}
	}

	return nil
}

// isStrictAncestor reports whether directory dir is above path.
func isStrictAncestor(dir, path string) bool {
	if dir == "/" {
		return path != "/"
	}

	return strings.HasPrefix(path, dir+"/")
}

// findMountByPath returns the mount that holds path: the entry with the
// longest mount point that is a prefix of path. Of two entries on the same
// mount point, the later one hides the earlier one.
func findMountByPath(entries []MountEntry, path string) *MountEntry {
	var best *MountEntry

	for i := range entries {
		mp := entries[i].MountPoint

		under := path == mp || mp == "/" || strings.HasPrefix(path, mp+"/")
		if !under {
			continue
		}

		if best == nil || len(mp) >= len(best.MountPoint) {
			best = &entries[i]
		}
	}

	return best
}

// unescapeMountField decodes the octal escapes (\040 for a space) in a
// mountinfo field.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}

	var b strings.Builder

	b.Grow(len(s))

	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var v byte

			ok := true

			for _, c := range []byte(s[i+1 : i+4]) {
				if c < '0' || c > '7' {
					ok = false

					break
				}

				v = v*8 + (c - '0')
			}

			if ok {
				b.WriteByte(v)

				i += 3

				continue
			}
		}

		b.WriteByte(s[i])
	}

	return b.String()
}
