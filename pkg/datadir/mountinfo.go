package datadir

import (
	"fmt"
	"os"
	"slices"
	"strings"
)

// selfMountInfoPath lists the mounts in this process's mount namespace.
const selfMountInfoPath = "/proc/self/mountinfo"

// mountInfoEntry is the part of one /proc/<pid>/mountinfo line that tells
// which filesystem a mount shows at its mount point.
type mountInfoEntry struct {
	// ID and ParentID link a mount to the mount it is attached to. A mount
	// stacked on another at the same mount point has the lower one as parent.
	ID       string
	ParentID string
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
	var entries []mountInfoEntry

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
			Root:       mountInfoUnescaper.Replace(fields[3]),
			MountPoint: mountInfoUnescaper.Replace(fields[4]),
			FSType:     fields[sep+1],
			Source:     mountInfoUnescaper.Replace(fields[sep+2]),
		})
	}

	return entries
}
