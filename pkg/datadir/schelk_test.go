package datadir

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// overVolumeMount is a bind of a host directory stacked on the volume.
	overVolumeMount = "300 201 8:1 /other /schelk rw,relatime - ext4 /dev/sda1 rw"
	// dmNodeVolumeMount is the volume with its source spelled as the dm node.
	dmNodeVolumeMount = "200 1 253:0 / /schelk rw,noatime shared:2 - ext4 /dev/dm-0 rw"
	// spoofedSourceMount names the volume's /dev/mapper path as its source but
	// is a filesystem on a plain disk partition, not the dm-era device.
	spoofedSourceMount = "200 1 8:2 / /schelk rw,relatime shared:2 - ext4 /dev/mapper/bench_era rw"
	// otherDMVolumeMount is the whole filesystem of another dm device.
	otherDMVolumeMount = "200 1 253:2 / /schelk rw,noatime shared:2 - ext4 /dev/mapper/other_era rw"
)

// fakeDMNames is the device-mapper name that sysfs reports for each device
// number; any other device is not a dm device.
var fakeDMNames = map[string]string{"253:0": "bench_era", "253:1": "my_era", "253:2": "other_era"}

func fakeDMName(majMin string) (string, error) {
	name, ok := fakeDMNames[majMin]
	if !ok {
		return "", fmt.Errorf("device %s: %w", majMin, os.ErrNotExist)
	}

	return name, nil
}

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
// view until `schelk mount` or `schelk restore` runs, and the after view from
// then on.
type fakeSchelkHost struct {
	before, after schelkView
	mountErr      error
	mountCalls    int
	restoreErr    error
	restoreCalls  int
}

func (f *fakeSchelkHost) view() schelkView {
	if f.mountCalls > 0 || f.restoreCalls > 0 {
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
		dmName: fakeDMName,
		mount: func(context.Context) error {
			f.mountCalls++

			return f.mountErr
		},
		restore: func(context.Context) error {
			f.restoreCalls++

			return f.restoreErr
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
			name:   "mounted volume spelled as the dm node does not mount",
			before: schelkView{state: mounted, mounts: mountTable(rootMount, dmNodeVolumeMount)},
		},
		{
			name:    "mounted but a non-dm filesystem claims the volume's source is inconsistent",
			before:  schelkView{state: mounted, mounts: mountTable(rootMount, spoofedSourceMount)},
			wantErr: "full-recover",
		},
		{
			name:    "mounted but another dm device is visible is inconsistent",
			before:  schelkView{state: mounted, mounts: mountTable(rootMount, otherDMVolumeMount)},
			wantErr: "full-recover",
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

// TestSchelkRestoreVerification covers the check after `schelk restore` that
// both RestoreSchelk and the provider's Prepare run: the state must say mounted
// and the mount point must show the volume, not whatever else is mounted there.
func TestSchelkRestoreVerification(t *testing.T) {
	unmounted := &SchelkState{MountPoint: "/schelk"}
	mounted := &SchelkState{MountPoint: "/schelk", IsMounted: true}

	tests := []struct {
		name             string
		before, after    schelkView
		restoreErr       error
		wantRestoreCalls int
		wantErr          string
	}{
		{
			name:             "restored volume visible on the host",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, hostVolumeMount)},
			wantRestoreCalls: 1,
		},
		{
			name:             "restored volume propagated over the base bind",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount, propagatedVolumeMount)},
			wantRestoreCalls: 1,
		},
		{
			name:             "restored volume spelled as the dm node",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, dmNodeVolumeMount)},
			wantRestoreCalls: 1,
		},
		{
			name:             "another dm device visible after restore",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, otherDMVolumeMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:             "non-dm filesystem with the volume's source text after restore",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, spoofedSourceMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:             "dirty mounted volume restored in place",
			before:           schelkView{state: mounted, mounts: mountTable(rootMount, hostVolumeMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, hostVolumeMount)},
			wantRestoreCalls: 1,
		},
		{
			name:             "only the base bind is visible after restore",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount, baseBindMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:             "nothing at the mount point after restore",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mounts: mountTable(rootMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:   "volume hidden by a mount over it after restore",
			before: schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			after: schelkView{state: mounted, mounts: mountTable(
				rootMount, baseBindMount, propagatedVolumeMount, overVolumeMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:             "state still says unmounted after restore",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: unmounted, mounts: mountTable(rootMount, hostVolumeMount)},
			wantRestoreCalls: 1,
			wantErr:          "reported success",
		},
		{
			name:             "restore failure fails closed",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount, baseBindMount)},
			restoreErr:       errors.New("`schelk restore` failed: exit status 1 (output: boom)"),
			wantRestoreCalls: 1,
			wantErr:          "boom",
		},
		{
			name:    "unreadable state fails without restoring",
			before:  schelkView{stateErr: errors.New("parsing state.json: unexpected end of JSON input")},
			wantErr: "unexpected end of JSON input",
		},
		{
			name:    "no mount point fails without restoring",
			before:  schelkView{state: &SchelkState{}},
			wantErr: "no mount_point",
		},
		{
			name:             "unreadable state after restore fails",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{stateErr: errors.New("state.json vanished")},
			wantRestoreCalls: 1,
			wantErr:          "state.json vanished",
		},
		{
			name:             "unreadable mount table after restore fails",
			before:           schelkView{state: unmounted, mounts: mountTable(rootMount)},
			after:            schelkView{state: mounted, mountsErr: errors.New("no procfs")},
			wantRestoreCalls: 1,
			wantErr:          "no procfs",
		},
	}

	// Both callers run `schelk restore` and then the same verification.
	callers := []struct {
		name string
		run  func(t *testing.T, m *schelkMounter) error
	}{
		{
			name: "RestoreSchelk",
			run: func(_ *testing.T, m *schelkMounter) error {
				return m.restoreBaseline(context.Background())
			},
		},
		{
			name: "Prepare",
			run: func(t *testing.T, m *schelkMounter) error {
				t.Helper()

				p := testSchelkProvider(m)

				prepared, err := p.Prepare(context.Background(), &ProviderConfig{
					InstanceID: "test",
					SourceDir:  "/schelk/data",
				})
				if err == nil {
					assert.Equal(t, "/schelk/data", prepared.MountPath)
				}

				return err
			},
		},
	}

	for _, caller := range callers {
		for _, tt := range tests {
			t.Run(caller.name+"/"+tt.name, func(t *testing.T) {
				host := &fakeSchelkHost{before: tt.before, after: tt.after, restoreErr: tt.restoreErr}

				err := caller.run(t, host.mounter())

				assert.Equal(t, tt.wantRestoreCalls, host.restoreCalls, "schelk restore calls")
				assert.Zero(t, host.mountCalls, "schelk mount calls")

				if tt.wantErr == "" {
					require.NoError(t, err)

					return
				}

				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			})
		}
	}
}

func TestSchelkProviderPrepare_SourceOutsideMountPoint(t *testing.T) {
	host := &fakeSchelkHost{
		before: schelkView{state: &SchelkState{MountPoint: "/schelk"}, mounts: mountTable(rootMount)},
	}

	_, err := testSchelkProvider(host.mounter()).Prepare(context.Background(), &ProviderConfig{
		InstanceID: "test",
		SourceDir:  "/elsewhere/data",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not under schelk mount point")
	assert.Zero(t, host.restoreCalls, "schelk restore calls")
}

// testSchelkProvider returns a schelk provider that uses m instead of the real
// schelk, state file and mount table, and discards its logs.
func testSchelkProvider(m *schelkMounter) *schelkProvider {
	log := logrus.New()
	log.SetOutput(io.Discard)

	return &schelkProvider{
		log:        log,
		newMounter: func(logrus.FieldLogger) *schelkMounter { return m },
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
			name:  "whole filesystem of the default dm device",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "253:0", Root: "/", Source: "/dev/mapper/bench_era"},
			want:  true,
		},
		{
			name:  "dm node spelling of the source",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "253:0", Root: "/", Source: "/dev/dm-0"},
			want:  true,
		},
		{
			name:  "whole filesystem of a named dm device",
			state: customName,
			mount: &mountInfoEntry{MajMin: "253:1", Root: "/", Source: "/dev/dm-1"},
			want:  true,
		},
		{
			name:  "source text of the volume on a non-dm device",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "8:2", Root: "/", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "source text of the volume on another dm device",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "253:2", Root: "/", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "another dm device",
			state: customName,
			mount: &mountInfoEntry{MajMin: "253:0", Root: "/", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "bind of the bare mount-point directory",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "8:1", Root: "/schelk", Source: "/dev/sda1"},
		},
		{
			name:  "bind of a directory inside the volume",
			state: defaultName,
			mount: &mountInfoEntry{MajMin: "253:0", Root: "/tier", Source: "/dev/mapper/bench_era"},
		},
		{
			name:  "nothing mounted",
			state: defaultName,
		},
	}

	m := (&fakeSchelkHost{}).mounter()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, m.isSchelkVolume(tt.state, tt.mount))
		})
	}
}

func TestIsSchelkVolume_UnreadableSysfsFailsClosed(t *testing.T) {
	m := (&fakeSchelkHost{}).mounter()
	m.dmName = func(string) (string, error) { return "", errors.New("sysfs not mounted") }

	volume := &mountInfoEntry{MajMin: "253:0", Root: "/", Source: "/dev/mapper/bench_era"}
	assert.False(t, m.isSchelkVolume(&SchelkState{MountPoint: "/schelk"}, volume))
}

func TestReadDMName(t *testing.T) {
	sysfs := t.TempDir()
	dmDir := filepath.Join(sysfs, "dev", "block", "253:0", "dm")
	require.NoError(t, os.MkdirAll(dmDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dmDir, "name"), []byte("bench_era\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(sysfs, "dev", "block", "8:1"), 0o755))

	name, err := readDMName(sysfs, "253:0")
	require.NoError(t, err)
	assert.Equal(t, "bench_era", name)

	_, err = readDMName(sysfs, "8:1")
	require.Error(t, err, "a device without dm/name is not a dm device")

	_, err = readDMName(sysfs, "../../etc")
	require.Error(t, err, "only a major:minor device number is looked up")
}

func TestReadSchelkState_DMEraName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	data := `{"mount_point":"/schelk","is_mounted":true,"dm_era_name":"my_era","fstype":"ext4"}`
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	state, err := ReadSchelkState(path)
	require.NoError(t, err)
	assert.Equal(t, "my_era", state.dmEraName())

	// State files that predate dm_era_name use schelk's default device name.
	writeSchelkState(t, "/schelk")

	state, err = ReadSchelkState(SchelkStatePath())
	require.NoError(t, err)
	assert.Equal(t, "bench_era", state.dmEraName())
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
