package datadir

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// mountInfoEntry is the part of one /proc/<pid>/mountinfo line that tells
// which filesystem a mount shows at its mount point.
type mountInfoEntry struct {
	// ID and ParentID link a mount to the mount it is attached to. A mount
	// stacked on another at the same mount point has the lower one as parent.
	ID       string
	ParentID string
	// MajMin is the "major:minor" number of the device that holds the
	// filesystem. It identifies the device; Source is only how the mount
	// named it.
	MajMin string
	// Root is the directory of the source filesystem that the mount shows:
	// "/" for a whole filesystem, the directory for a bind of a directory.
	Root       string
	MountPoint string
	FSType     string
	Source     string
}

// mountInfoUnescaper decodes the octal escapes that the kernel writes for the
// characters it mangles in mountinfo fields.
var mountInfoUnescaper = strings.NewReplacer(
	`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`, `\043`, "#",
)

// readMountInfo reads and parses a mountinfo file.
func readMountInfo(path string) ([]mountInfoEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	return parseMountInfo(string(data)), nil
}

// parseMountInfo parses the mountinfo format (see proc_pid_mountinfo(5)):
//
//	36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue
//
// The optional fields after the mount options end at the "-" separator.
// Malformed lines are skipped.
func parseMountInfo(data string) []mountInfoEntry {
	entries := make([]mountInfoEntry, 0, strings.Count(data, "\n")+1)

	for line := range strings.Lines(data) {
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}

		sep := slices.Index(fields[6:], "-") + 6
		if sep < 6 || sep+2 >= len(fields) {
			continue
		}

		entries = append(entries, mountInfoEntry{
			ID:         fields[0],
			ParentID:   fields[1],
			MajMin:     fields[2],
			Root:       mountInfoUnescaper.Replace(fields[3]),
			MountPoint: mountInfoUnescaper.Replace(fields[4]),
			FSType:     fields[sep+1],
			Source:     mountInfoUnescaper.Replace(fields[sep+2]),
		})
	}

	return entries
}

// topMountAt returns the mount that is visible at mountPoint, or nil when
// nothing is mounted there. Mounts can stack on one mount point, e.g. a
// filesystem propagated over a container's bind of the bare directory. The
// visible one is the mount that no other mount at that point is attached to.
func topMountAt(entries []mountInfoEntry, mountPoint string) *mountInfoEntry {
	var top *mountInfoEntry

	for i := range entries {
		if entries[i].MountPoint == mountPoint && !coveredAt(entries, &entries[i]) {
			top = &entries[i]
		}
	}

	return top
}

// coveredAt reports whether another mount is stacked on m at its mount point.
func coveredAt(entries []mountInfoEntry, m *mountInfoEntry) bool {
	return slices.ContainsFunc(entries, func(e mountInfoEntry) bool {
		return e.MountPoint == m.MountPoint && e.ParentID == m.ID && e.ID != m.ID
	})
}
