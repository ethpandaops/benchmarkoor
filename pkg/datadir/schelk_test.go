package datadir

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installFakeSchelk writes a shell shim that runs the given body and
// wires PATH + BENCHMARKOOR_SCHELK_BIN so RunSchelk picks it up. The
// shim's PATH keeps the original system PATH appended so shell
// builtins like `sleep` remain available inside the shim.
func installFakeSchelk(t *testing.T, body string) {
	t.Helper()

	dir := t.TempDir()
	binPath := filepath.Join(dir, "schelk")
	script := fmt.Sprintf("#!/bin/sh\n%s\n", body)
	require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BENCHMARKOOR_SCHELK_BIN", binPath)
}

// writeSchelkState writes a state.json with the given mount_point and points
// SCHELK_STATE at it.
func writeSchelkState(t *testing.T, mountPoint string) {
	t.Helper()

	statePath := filepath.Join(t.TempDir(), "state.json")
	data := fmt.Sprintf(`{"mount_point":%q,"is_mounted":true}`, mountPoint)
	require.NoError(t, os.WriteFile(statePath, []byte(data), 0o600))
	t.Setenv("SCHELK_STATE", statePath)
}

func TestSchelkDir(t *testing.T) {
	t.Run("no state file is not a schelk dir", func(t *testing.T) {
		t.Setenv("SCHELK_STATE", filepath.Join(t.TempDir(), "absent.json"))

		mp, isSchelk, err := SchelkDir("/some/dir")
		require.NoError(t, err)
		assert.False(t, isSchelk)
		assert.Empty(t, mp)
	})

	t.Run("output_dir under the mount is a schelk dir", func(t *testing.T) {
		mount := t.TempDir()
		writeSchelkState(t, mount)

		mp, isSchelk, err := SchelkDir(filepath.Join(mount, "eth", "geth"))
		require.NoError(t, err)
		assert.True(t, isSchelk)
		assert.Equal(t, mount, mp)
	})

	t.Run("output_dir outside the mount is not a schelk dir", func(t *testing.T) {
		mount := t.TempDir()
		writeSchelkState(t, mount)

		mp, isSchelk, err := SchelkDir(filepath.Join(t.TempDir(), "geth"))
		require.NoError(t, err)
		assert.False(t, isSchelk)
		assert.Equal(t, mount, mp)
	})
}

func TestEnsureSchelkMounted_NoMountPoint(t *testing.T) {
	writeSchelkState(t, "")

	err := EnsureSchelkMounted(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no mount_point")
}

// Mount table fixtures. The base bind is a container's bind of the bare
// /schelk directory from the host root filesystem, which the container needs
// so that schelk's later mount propagates in. The volume lines are schelk's
// dm-era filesystem: mounted on the host, or propagated over the base bind.
const (
	rootMount             = "1 0 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw"
	baseBindMount         = "100 1 8:1 /schelk /schelk rw,relatime master:1 - ext4 /dev/sda1 rw"
	hostVolumeMount       = "200 1 253:0 / /schelk rw,noatime shared:2 - ext4 /dev/mapper/bench_era rw"
	propagatedVolumeMount = "201 100 253:0 / /schelk rw,noatime master:2 - ext4 /dev/mapper/bench_era rw"
)

func mountTable(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

// schelkView is what schelk's state file and the mount table show.
type schelkView struct {
	state     *SchelkState
	stateErr  error
	mounts    string
	mountsErr error
}

// fakeSchelkHost stands in for schelk and the kernel: it serves the before
// view until `schelk mount` runs, and the after view from then on.
type fakeSchelkHost struct {
	before, after schelkView
	mountErr      error
	mountCalls    int
}

func (f *fakeSchelkHost) view() schelkView {
	if f.mountCalls > 0 {
		return f.after
	}

	return f.before
}

func (f *fakeSchelkHost) mounter() *schelkMounter {
	return &schelkMounter{
		bin:       "schelk",
		statePath: "/var/lib/schelk/state.json",
		readState: func() (*SchelkState, error) {
			v := f.view()

			return v.state, v.stateErr
		},
		readMounts: func() ([]mountInfoEntry, error) {
			v := f.view()
			if v.mountsErr != nil {
				return nil, v.mountsErr
			}

			return parseMountInfo(v.mounts), nil
		},
		mount: func(context.Context) error {
			f.mountCalls++

			return f.mountErr
		},
	}
}

func TestEnsureSchelkMounted(t *testing.T) {
	unmounted := &SchelkState{MountPoint: "/schelk"}
	mounted := &SchelkState{MountPoint: "/schelk", IsMounted: true}

	tests := []struct {
		name           string
		before, after  schelkView
		mountErr       error
		wantMountCalls int
		wantErr        string
	}{
		{
			name:           "unmounted with a container base bind mounts over it",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			after:          schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount, propagatedVolumeMount)},
			wantMountCalls: 1,
		},
		{
			name:           "unmounted with nothing at the mount point mounts",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:          schelkView{state: mounted, mounts: mountTable(rootMount, hostVolumeMount)},
			wantMountCalls: 1,
		},
		{
			name:   "mounted on the host does not mount",
			before: schelkView{state: mounted, mounts: mountTable(rootMount, hostVolumeMount)},
		},
		{
			name:   "mounted and propagated over the base bind does not mount",
			before: schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount, propagatedVolumeMount)},
		},
		{
			name:    "mounted but only the base bind is visible is inconsistent",
			before:  schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount)},
			wantErr: "full-recover",
		},
		{
			name:    "mounted but nothing at the mount point is inconsistent",
			before:  schelkView{state: mounted, mounts: mountTable(rootMount)},
			wantErr: "full-recover",
		},
		{
			name:           "mount succeeds but only the base bind is visible after it",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			after:          schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount)},
			wantMountCalls: 1,
			wantErr:        "reported success",
		},
		{
			name:           "mount succeeds but state still says unmounted",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:          schelkView{state: unmounted, mounts: mountTable(rootMount, hostVolumeMount)},
			wantMountCalls: 1,
			wantErr:        "reported success",
		},
		{
			name:           "mount failure fails closed",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			mountErr:       errors.New("`schelk mount` failed: exit status 1 (output: boom)"),
			wantMountCalls: 1,
			wantErr:        "boom",
		},
		{
			name:    "unreadable state fails without mounting",
			before:  schelkView{stateErr: errors.New("parsing state.json: unexpected end of JSON input")},
			wantErr: "unexpected end of JSON input",
		},
		{
			name:           "unreadable state after mount fails",
			before:         schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:          schelkView{stateErr: errors.New("state.json vanished")},
			wantMountCalls: 1,
			wantErr:        "state.json vanished",
		},
		{
			name:    "unreadable mount table fails",
			before:  schelkView{state: mounted, mountsErr: errors.New("no procfs")},
			wantErr: "no procfs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := &fakeSchelkHost{before: tt.before, after: tt.after, mountErr: tt.mountErr}

			err := host.mounter().ensureMounted(context.Background())

			assert.Equal(t, tt.wantMountCalls, host.mountCalls, "schelk mount calls")

			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestIsSchelkVolume(t *testing.T) {
	defaultName := &SchelkState{MountPoint: "/schelk"}
	customName := &SchelkState{MountPoint: "/schelk", DMEraName: "my_era"}

	tests := []struct {
		name  string
		state *SchelkState
		mount *mountInfoEntry
		want  bool
	}{
		{
			name:  "dm-era filesystem of the default device",
			state: defaultName,
			mount: &mountInfoEntry{Root: "/", MountPoint: "/schelk", Source: "/dev/mapper/bench_era"},
			want:  true,
		},
		{
			name:  "dm-era filesystem of a named device",
			state: customName,
			mount: &mountInfoEntry{Root: "/", MountPoint: "/schelk", Source: "/dev/mapper/my_era"},
			want:  true,
		},
		{
			name:  "bind of the bare mount-point directory",
			state: defaultName,
			mount: &mountInfoEntry{Root: "/schelk", MountPoint: "/schelk", Source: "/dev/sda1"},
		},
		{
			name:  "bind of a directory inside the volume",
			state: defaultName,
			mount: &mountInfoEntry{Root: "/tier", MountPoint: "/schelk", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "another dm-era device",
			state: customName,
			mount: &mountInfoEntry{Root: "/", MountPoint: "/schelk", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "nothing mounted",
			state: defaultName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isSchelkVolume(tt.state, tt.mount))
		})
	}
}

func TestReadSchelkState_DMEraName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"mount_point":"/schelk","is_mounted":true,"dm_era_name":"my_era","fstype":"ext4"}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	state, err := ReadSchelkState(path)
	require.NoError(t, err)
	assert.Equal(t, "/dev/mapper/my_era", state.devicePath())

	// State files that predate dm_era_name use schelk's default device name.
	writeSchelkState(t, "/schelk")

	state, err = ReadSchelkState(SchelkStatePath())
	require.NoError(t, err)
	assert.Equal(t, "/dev/mapper/bench_era", state.devicePath())
}

func TestRestoreSchelk_NoMountPoint(t *testing.T) {
	writeSchelkState(t, "")

	err := RestoreSchelk(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no mount_point")
}

func TestRestoreSchelk_NoStateFile(t *testing.T) {
	t.Setenv("SCHELK_STATE", filepath.Join(t.TempDir(), "absent.json"))

	err := RestoreSchelk(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestSchelkPromote(t *testing.T) {
	t.Run("invokes promote -y", func(t *testing.T) {
		installFakeSchelk(t, `[ "$1" = promote ] && [ "$2" = "-y" ] && exit 0 || exit 3`)
		require.NoError(t, SchelkPromote(context.Background(), nil))
	})

	t.Run("surfaces failure with output", func(t *testing.T) {
		installFakeSchelk(t, "echo nope >&2\nexit 1")

		err := SchelkPromote(context.Background(), nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "promote")
		assert.Contains(t, err.Error(), "nope")
	})
}

func TestRunSchelk_HappyPath(t *testing.T) {
	installFakeSchelk(t, "echo hello\nexit 0")

	output, err := RunSchelk(context.Background(), nil, "anyarg")
	require.NoError(t, err)
	assert.Contains(t, string(output), "hello")
}

func TestRunSchelk_NonZeroExitSurfacesOutput(t *testing.T) {
	installFakeSchelk(t, "echo boom >&2\nexit 7")

	output, err := RunSchelk(context.Background(), nil, "arg")
	require.Error(t, err)
	assert.Contains(t, string(output), "boom")
}

func TestRunSchelk_FinishesWithinGraceAfterCancel(t *testing.T) {
	// Shim sleeps 200ms then exits cleanly. ctx is cancelled immediately,
	// but the 2s grace window must let schelk finish naturally — so
	// RunSchelk should return success, not a kill error.
	installFakeSchelk(t, "sleep 0.2\necho done\nexit 0")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	output, err := runSchelkWithGrace(ctx, nil, 2*time.Second, "arg")
	require.NoError(t, err)
	assert.Contains(t, string(output), "done")
}

func TestRunSchelk_KilledWhenGraceExpires(t *testing.T) {
	// Shim ignores SIGTERM and sleeps longer than the 100ms grace, so
	// only SIGKILL after grace expiry can stop it. The call should
	// return shortly after the grace window with a "did not complete"
	// error — not block for the full sleep.
	installFakeSchelk(t, "trap '' TERM\nsleep 5\nexit 0")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := runSchelkWithGrace(ctx, nil, 100*time.Millisecond, "arg")
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not complete within")
	assert.Less(t, elapsed, 2*time.Second, "should return shortly after grace window")
}

func TestSchelkLockHeld(t *testing.T) {
	lockErr := "Error:\n   0: Another schelk process is already running " +
		"(flock on /var/lib/schelk/schelk.lock): EAGAIN: Try again"

	assert.True(t, schelkLockHeld([]byte(lockErr)))
	assert.False(t, schelkLockHeld([]byte("Volume is already mounted")))
	assert.False(t, schelkLockHeld([]byte("no such device")))

	// Naming the lock file is not contention: an unwritable or missing lock
	// path must surface immediately rather than burn the whole retry budget.
	assert.False(t, schelkLockHeld(
		[]byte("failed to open /var/lib/schelk/schelk.lock: permission denied")))
}

func TestMountWaitingForLock_NilLoggerDoesNotPanic(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "attempts")
	installFakeSchelk(t, fmt.Sprintf(`
n=$(cat %[1]s 2>/dev/null || echo 0)
n=$((n+1)); echo $n > %[1]s
if [ "$n" -lt 2 ]; then
  echo "Another schelk process is already running (flock on /var/lib/schelk/schelk.lock): EAGAIN"
  exit 1
fi
exit 0
`, counter))

	// config.go calls EnsureSchelkMounted with a nil logger, and RunSchelk
	// documents that log may be nil — the retry path must honour that.
	require.NotPanics(t, func() {
		err := mountWaitingForLock(context.Background(), nil, "schelk", time.Millisecond)
		require.NoError(t, err)
	})
}

func TestMountWaitingForLock_RetriesUntilLockClears(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "attempts")
	// Fail with the flock error for the first two attempts, then succeed.
	installFakeSchelk(t, fmt.Sprintf(`
n=$(cat %[1]s 2>/dev/null || echo 0)
n=$((n+1)); echo $n > %[1]s
if [ "$n" -lt 3 ]; then
  echo "Another schelk process is already running (flock on /var/lib/schelk/schelk.lock): EAGAIN"
  exit 1
fi
exit 0
`, counter))

	err := mountWaitingForLock(context.Background(), logrus.New(), "schelk", time.Millisecond)
	require.NoError(t, err)

	data, readErr := os.ReadFile(counter)
	require.NoError(t, readErr)
	assert.Equal(t, "3\n", string(data), "should retry until the lock clears")
}

func TestMountWaitingForLock_NonLockErrorFailsImmediately(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "attempts")
	installFakeSchelk(t, fmt.Sprintf(`
n=$(cat %[1]s 2>/dev/null || echo 0)
echo $((n+1)) > %[1]s
echo "Volume is already mounted"
exit 1
`, counter))

	err := mountWaitingForLock(context.Background(), logrus.New(), "schelk", time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Volume is already mounted")

	data, readErr := os.ReadFile(counter)
	require.NoError(t, readErr)
	assert.Equal(t, "1\n", string(data), "non-lock errors must not retry")
}
