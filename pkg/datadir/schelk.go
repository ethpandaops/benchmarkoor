package datadir

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

// DefaultSchelkStatePath is the default schelk state file location.
const DefaultSchelkStatePath = "/var/lib/schelk/state.json"

// SchelkBinaryEnv overrides the schelk executable used by the provider
// and by config preflight. Useful when running under sudo with a
// sanitized PATH that does not include ~/.cargo/bin or wherever
// `schelk` is installed.
const SchelkBinaryEnv = "BENCHMARKOOR_SCHELK_BIN"

// DefaultSchelkBinary is the binary name used when SchelkBinaryEnv is unset.
const DefaultSchelkBinary = "schelk"

// SchelkGracePeriod is the wall-clock budget granted to an in-flight
// schelk command after the caller context is cancelled (typically by
// SIGTERM). Killing schelk mid-recover/restore leaves dm-era and
// state.json out of sync — usually only recoverable via
// `schelk full-recover` — so we wait for it to finish naturally rather
// than yanking it.
//
// var (not const) so tests can shorten it.
var SchelkGracePeriod = 60 * time.Second

// SchelkMountInfoPath is the mount table that the schelk mount and restore
// checks read to see which filesystem the schelk mount point shows: the
// mounts of this process's mount namespace.
//
// var (not const) so tests in other packages can point it at a fixture.
var SchelkMountInfoPath = "/proc/self/mountinfo"

// SchelkSysfsPath is the sysfs mount that the schelk mount and restore checks
// read to find the device-mapper name of the device that a mount is on.
//
// var (not const) so tests in other packages can point it at a fixture.
var SchelkSysfsPath = "/sys"

// SchelkBinary returns the schelk executable path: SchelkBinaryEnv if
// set, otherwise the unqualified binary name (resolved via PATH).
func SchelkBinary() string {
	if p := os.Getenv(SchelkBinaryEnv); p != "" {
		return p
	}

	return DefaultSchelkBinary
}

// RunSchelk invokes the schelk binary with the given args. Schelk is
// launched in its own process group (Setpgid) so a SIGTERM delivered
// to benchmarkoor's group is not propagated, and the parent ctx is
// only used to start a SchelkGracePeriod countdown — schelk is allowed
// to finish for up to SchelkGracePeriod after ctx is cancelled before
// it is killed. log may be nil.
//
// Returns combined stdout+stderr and the exec error (if any).
func RunSchelk(ctx context.Context, log logrus.FieldLogger, args ...string) ([]byte, error) {
	return runSchelkWithGrace(ctx, log, SchelkGracePeriod, args...)
}

func runSchelkWithGrace(
	ctx context.Context,
	log logrus.FieldLogger,
	grace time.Duration,
	args ...string,
) ([]byte, error) {
	bin := SchelkBinary()

	//nolint:gosec // bin resolves to a controlled binary name or env override.
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var buf bytes.Buffer

	cmd.Stdout = &buf
	cmd.Stderr = &buf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting `%s %s`: %w", bin, strings.Join(args, " "), err)
	}

	waitErrCh := make(chan error, 1)
	go func() { waitErrCh <- cmd.Wait() }()

	select {
	case waitErr := <-waitErrCh:
		return buf.Bytes(), waitErr
	case <-ctx.Done():
		if log != nil {
			log.WithFields(logrus.Fields{
				"args":  args,
				"grace": grace,
			}).Warn("Context cancelled; waiting for schelk to finish before killing")
		}
	}

	select {
	case waitErr := <-waitErrCh:
		return buf.Bytes(), waitErr
	case <-time.After(grace):
		// schelk is the leader of its own process group (Setpgid above),
		// so signal the entire group to also bring down any child it
		// forked (e.g. dmsetup, rsync). Without this, cmd.Wait() blocks
		// on the stdout pipe held open by grandchildren.
		if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil && log != nil {
			log.WithError(killErr).Warn("Failed to kill schelk process group after grace period")
		}

		<-waitErrCh

		return buf.Bytes(), fmt.Errorf(
			"`%s %s` did not complete within %s after shutdown signal",
			bin, strings.Join(args, " "), grace,
		)
	}
}

// SchelkProvider implements Provider by binding to a schelk-managed mount.
//
// schelk maintains a single scratch mount at a fixed mount point, restored
// from a pristine virgin baseline via `schelk recover`. Unlike the ZFS or
// copy providers, Prepare does not produce an isolated clone per call —
// instead it verifies that the schelk scratch volume is mounted (mounting
// it if necessary) and returns the configured source_dir, which must live
// under the schelk mount point. Cleanup runs `schelk recover` to restore
// the scratch volume to baseline.
//
// Pairing with rollback_strategy:
//   - container-recreate: Prepare/Cleanup runs per iteration, so recover
//     happens between every test.
//   - none / rpc-debug-setHead: Prepare/Cleanup runs once per container
//     lifecycle, so recover happens at end of run.
type SchelkProvider interface {
	Provider
}

// NewSchelkProvider creates a new schelk-backed datadir provider.
func NewSchelkProvider(log logrus.FieldLogger) SchelkProvider {
	return &schelkProvider{
		log:        log.WithField("component", "datadir-schelk"),
		newMounter: newSchelkMounter,
	}
}

// SchelkState mirrors the fields we care about from the schelk state file
// (see /var/lib/schelk/state.json). schelk owns the schema; we inspect
// mount_point to validate the source path, and is_mounted plus dm_era_name
// to tell whether the mount point shows the schelk volume.
type SchelkState struct {
	MountPoint string `json:"mount_point"`
	IsMounted  bool   `json:"is_mounted"`
	// DMEraName names the dm-era device that schelk mounts at MountPoint.
	// Empty in state files that predate the field.
	DMEraName string `json:"dm_era_name"`
}

// defaultSchelkDMEraName is the dm-era device name schelk uses when its
// state file names none.
const defaultSchelkDMEraName = "bench_era"

// dmEraName returns the name of the dm-era device that schelk mounts at
// MountPoint, defaulting as schelk does for state files without one.
func (s *SchelkState) dmEraName() string {
	if s.DMEraName == "" {
		return defaultSchelkDMEraName
	}

	return s.DMEraName
}

// dmDevice is a device-mapper device as sysfs lists it.
type dmDevice struct {
	Kernel string // kernel name, such as "dm-0"
	MajMin string // device number, "major:minor"
}

// findDMDevice returns the device-mapper device that sysfs lists under the dm
// name, and whether one exists. It fails when sysfs cannot be read, so that a
// namespace without sysfs is not mistaken for a host without the device.
func findDMDevice(sysfs, name string) (dmDevice, bool, error) {
	blockDir := filepath.Join(sysfs, "block")

	entries, err := os.ReadDir(blockDir)
	if err != nil {
		return dmDevice{}, false, fmt.Errorf("listing block devices: %w", err)
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "dm-") {
			continue
		}

		dir := filepath.Join(blockDir, e.Name())

		data, err := os.ReadFile(filepath.Join(dir, "dm", "name"))
		if err != nil {
			return dmDevice{}, false, fmt.Errorf("reading dm name of %s: %w", e.Name(), err)
		}

		if strings.TrimSpace(string(data)) != name {
			continue
		}

		dev, err := os.ReadFile(filepath.Join(dir, "dev"))
		if err != nil {
			return dmDevice{}, false, fmt.Errorf("reading device number of %s: %w", e.Name(), err)
		}

		return dmDevice{Kernel: e.Name(), MajMin: strings.TrimSpace(string(dev))}, true, nil
	}

	return dmDevice{}, false, nil
}

type schelkProvider struct {
	log logrus.FieldLogger
	// newMounter returns the schelk state, mount table and commands that
	// Prepare uses. Tests replace it.
	newMounter func(log logrus.FieldLogger) *schelkMounter
}

// Ensure interface compliance.
var _ SchelkProvider = (*schelkProvider)(nil)

// Prepare guarantees the schelk scratch volume is at the virgin baseline
// and mounted before returning. It always runs `schelk restore` (recover
// + mount) so a prior dirty or inconsistent state from a crashed run
// cannot leak into this benchmark. cfg.SourceDir must be the schelk
// mount point or a subdirectory of it.
func (p *schelkProvider) Prepare(ctx context.Context, cfg *ProviderConfig) (*PreparedDir, error) {
	m := p.newMounter(p.log)

	state, err := m.readState()
	if err != nil {
		return nil, fmt.Errorf("reading schelk state: %w", err)
	}

	if state.MountPoint == "" {
		return nil, fmt.Errorf("schelk state has no mount_point — run `schelk init-new` or `schelk init-from` first")
	}

	sourceAbs, err := filepath.Abs(cfg.SourceDir)
	if err != nil {
		return nil, fmt.Errorf("resolving source_dir: %w", err)
	}

	if !pathIsUnderMountpoint(sourceAbs, state.MountPoint) {
		return nil, fmt.Errorf(
			"source_dir %q is not under schelk mount point %q",
			sourceAbs, state.MountPoint,
		)
	}

	p.log.WithFields(logrus.Fields{
		"mount_point": state.MountPoint,
		"instance_id": cfg.InstanceID,
	}).Info("Running `schelk restore` to ensure baseline + mounted")

	// `restore` = recover (surgical block restore from virgin) + mount.
	// Idempotent and fast when already at baseline. If the state is
	// inconsistent (e.g. post-crash), schelk will surface the error and
	// the user must run `schelk full-recover` once before retrying.
	if err := m.restore(ctx); err != nil {
		return nil, err
	}

	// Check that the restored volume is what the mount point shows. A mount
	// there that is not the volume, such as a container's bind of the bare
	// directory when the restore's mount did not propagate, would hand the
	// client an empty or foreign datadir.
	if err := m.verifyVisible("restore"); err != nil {
		return nil, err
	}

	p.log.WithFields(logrus.Fields{
		"mount_point": state.MountPoint,
		"source_dir":  sourceAbs,
		"instance_id": cfg.InstanceID,
	}).Info("schelk datadir ready")

	return &PreparedDir{
		MountPath: sourceAbs,
		Cleanup: func() error {
			return p.cleanup(state.MountPoint)
		},
	}, nil
}

// cleanup runs `schelk recover` to restore the scratch volume to the
// virgin baseline. Uses background context so cleanup completes even
// when the caller's context has been cancelled.
func (p *schelkProvider) cleanup(mountPoint string) error {
	p.log.WithField("mount_point", mountPoint).Info("Running `schelk recover` to restore baseline")

	if err := p.runSchelk(context.Background(), "recover", "-y"); err != nil {
		return fmt.Errorf("schelk recover: %w", err)
	}

	return nil
}

// runSchelk invokes the schelk binary with the given args, isolating
// it from benchmarkoor's process group and giving it up to
// SchelkGracePeriod to finish after ctx is cancelled.
func (p *schelkProvider) runSchelk(ctx context.Context, args ...string) error {
	output, err := RunSchelk(ctx, p.log, args...)
	if err != nil {
		return fmt.Errorf("`%s %s` failed: %w (output: %s)",
			SchelkBinary(), strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}

	p.log.WithFields(logrus.Fields{
		"args":   args,
		"output": strings.TrimSpace(string(output)),
	}).Debug("schelk command succeeded")

	return nil
}

// SchelkStatePath returns the state-file path, honouring SCHELK_STATE
// to match schelk's own behaviour.
func SchelkStatePath() string {
	if p := os.Getenv("SCHELK_STATE"); p != "" {
		return p
	}

	return DefaultSchelkStatePath
}

// ReadSchelkState reads and decodes the schelk JSON state file.
func ReadSchelkState(path string) (*SchelkState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("schelk state file %q not found — run `schelk init-new` or `schelk init-from` first", path)
		}

		return nil, fmt.Errorf("reading %q: %w", path, err)
	}

	var s SchelkState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parsing %q: %w", path, err)
	}

	return &s, nil
}

// SchelkDir reports whether outputDir lives under a configured schelk mount,
// returning the mount point when it does. When schelk is not set up (no state
// file) it returns isSchelk=false with no error, so callers that don't use
// schelk are unaffected. A malformed/unreadable existing state file is an error.
func SchelkDir(outputDir string) (mountPoint string, isSchelk bool, err error) {
	statePath := SchelkStatePath()
	if _, statErr := os.Stat(statePath); errors.Is(statErr, os.ErrNotExist) {
		return "", false, nil
	}

	state, err := ReadSchelkState(statePath)
	if err != nil {
		return "", false, err
	}

	if state.MountPoint == "" {
		return "", false, nil
	}

	abs, err := filepath.Abs(outputDir)
	if err != nil {
		return "", false, fmt.Errorf("resolving output_dir %q: %w", outputDir, err)
	}

	return state.MountPoint, pathIsUnderMountpoint(abs, state.MountPoint), nil
}

// EnsureSchelkMounted makes sure the schelk scratch volume is mounted and
// visible at its mount point. schelk's state decides whether the volume is
// mounted; the mount table must then show the volume's dm-era device at the
// mount point. Any other mount there, such as a container's bind of the bare
// mount-point directory, is not the volume: when the state says unmounted,
// EnsureSchelkMounted runs `schelk mount` regardless and then re-verifies
// both. It errors when schelk's recorded state and the kernel disagree (a
// crash artefact that only `schelk full-recover` resolves).
func EnsureSchelkMounted(ctx context.Context, log logrus.FieldLogger) error {
	return newSchelkMounter(log).ensureMounted(ctx)
}

// schelkMounter holds what the schelk mount and restore paths read and run:
// schelk's state, the mount table, `schelk mount` and `schelk restore`. Tests
// replace them to run without root, a schelk install or real mounts.
type schelkMounter struct {
	bin        string
	statePath  string
	readState  func() (*SchelkState, error)
	readMounts func() ([]mountInfoEntry, error)
	// findDM returns the device-mapper device with a dm name, and whether
	// one exists.
	findDM  func(name string) (dmDevice, bool, error)
	mount   func(ctx context.Context) error
	restore func(ctx context.Context) error
}

// newSchelkMounter returns a schelkMounter for the configured schelk binary,
// state file and this process's mount namespace.
func newSchelkMounter(log logrus.FieldLogger) *schelkMounter {
	bin := SchelkBinary()
	statePath := SchelkStatePath()
	mountInfoPath := SchelkMountInfoPath
	sysfsPath := SchelkSysfsPath

	return &schelkMounter{
		bin:        bin,
		statePath:  statePath,
		readState:  func() (*SchelkState, error) { return ReadSchelkState(statePath) },
		readMounts: func() ([]mountInfoEntry, error) { return readMountInfo(mountInfoPath) },
		findDM:     func(name string) (dmDevice, bool, error) { return findDMDevice(sysfsPath, name) },
		mount: func(ctx context.Context) error {
			return mountWaitingForLock(ctx, log, bin, schelkLockPollWait)
		},
		restore: func(ctx context.Context) error {
			output, err := RunSchelk(ctx, log, "restore", "-y")
			if err != nil {
				return fmt.Errorf("`%s restore` failed: %w (output: %s)",
					bin, err, strings.TrimSpace(string(output)))
			}

			if log != nil {
				log.WithField("output", strings.TrimSpace(string(output))).Debug("schelk restore succeeded")
			}

			return nil
		},
	}
}

func (m *schelkMounter) ensureMounted(ctx context.Context) error {
	state, err := m.readState()
	if err != nil {
		return err
	}

	if state.MountPoint == "" {
		return fmt.Errorf("schelk state has no mount_point — run `schelk init-new` or `schelk init-from` first")
	}

	if state.IsMounted {
		view, err := m.viewMountPoint(state)
		if err != nil {
			return err
		}

		switch {
		case view.showsVolume(state.dmEraName()):
			return nil
		case view.dmEraLive:
			// The device schelk mounts exists, so this is not the crash state
			// that full-recover resolves (full-recover refuses a live device).
			return fmt.Errorf(
				"schelk state at %q says is_mounted=true and %s exists, but %q shows %s: either "+
					"schelk's mount does not reach this mount namespace (%s) or the volume was "+
					"unmounted outside schelk",
				m.statePath, view.describeDMEra(state.dmEraName()), state.MountPoint,
				describeMount(view.visible), propagationHint(state.MountPoint),
			)
		default:
			// schelk state says mounted but its dm-era device is gone —
			// typically a crash or reboot left dm-era and state out of sync.
			// `schelk mount` will refuse ("Volume is already mounted"); only
			// `schelk full-recover` can re-establish a consistent baseline.
			return fmt.Errorf(
				"schelk state at %q says is_mounted=true but %s does not exist and %q shows %s "+
					"(inconsistent, likely from a prior crash) — run `%s full-recover` to reset, then retry",
				m.statePath, view.describeDMEra(state.dmEraName()), state.MountPoint,
				describeMount(view.visible), m.bin,
			)
		}
	}

	// The state says unmounted, so mount even when the mount point already
	// shows a mount: in a container that is the bind of the bare directory
	// that schelk's mount propagates over. schelk itself still refuses when
	// its own view of the mount point already holds a mount.
	if err := m.mount(ctx); err != nil {
		return err
	}

	return m.verifyVisible("mount")
}

// verifyVisible re-reads schelk's state and the mount table after the schelk
// command verb (mount or restore) and fails unless both show the volume at
// its mount point.
func (m *schelkMounter) verifyVisible(verb string) error {
	state, err := m.readState()
	if err != nil {
		return fmt.Errorf("re-reading schelk state after `%s %s`: %w", m.bin, verb, err)
	}

	view, err := m.viewMountPoint(state)
	if err != nil {
		return err
	}

	if !state.IsMounted || !view.showsVolume(state.dmEraName()) {
		return fmt.Errorf(
			"`%s %s` reported success but the schelk volume is not visible: state is_mounted=%t, "+
				"%q shows %s, want the whole filesystem of %s (%s)",
			m.bin, verb, state.IsMounted, state.MountPoint, describeMount(view.visible),
			view.describeDMEra(state.dmEraName()), propagationHint(state.MountPoint),
		)
	}

	return nil
}

// mountPointView is what the schelk mount point shows and which device schelk
// mounts there.
type mountPointView struct {
	// visible is the mount visible at the mount point, nil when none is.
	visible *mountInfoEntry
	// dmEra is the state's dm-era device, valid when dmEraLive is set.
	dmEra     dmDevice
	dmEraLive bool
}

// viewMountPoint reads the mount visible at state's mount point and looks up
// state's dm-era device.
func (m *schelkMounter) viewMountPoint(state *SchelkState) (mountPointView, error) {
	mounts, err := m.readMounts()
	if err != nil {
		return mountPointView{}, fmt.Errorf("checking mount status: %w", err)
	}

	dev, live, err := m.findDM(state.dmEraName())
	if err != nil {
		return mountPointView{}, fmt.Errorf(
			"looking up dm-era device %q in sysfs, which identifies the schelk volume: %w",
			state.dmEraName(), err,
		)
	}

	return mountPointView{
		visible:   topMountAt(mounts, filepath.Clean(state.MountPoint)),
		dmEra:     dev,
		dmEraLive: live,
	}, nil
}

// showsVolume reports whether the visible mount is the schelk volume: the
// whole filesystem of the live dm-era device dmEraName. The device number
// identifies the device; the mount's source text is not trusted, since the
// same device can be named /dev/mapper/<name> or /dev/dm-N and any filesystem
// can claim either. Any other mount at the mount point does not count, notably
// a bind of the bare mount-point directory such as the one a container needs
// for schelk's mount to propagate into it.
func (v mountPointView) showsVolume(dmEraName string) bool {
	if v.visible == nil || v.visible.Root != "/" || !v.dmEraLive {
		return false
	}

	if v.visible.MajMin == v.dmEra.MajMin {
		return true
	}

	// Filesystems such as btrfs report an anonymous device number (major 0)
	// rather than the block device they are on, so only the source names it.
	return strings.HasPrefix(v.visible.MajMin, "0:") &&
		(v.visible.Source == "/dev/mapper/"+dmEraName || v.visible.Source == "/dev/"+v.dmEra.Kernel)
}

// describeDMEra names the dm-era device for error messages.
func (v mountPointView) describeDMEra(dmEraName string) string {
	if !v.dmEraLive {
		return fmt.Sprintf("dm-era device %q", dmEraName)
	}

	return fmt.Sprintf("dm-era device %q (%s, device %s)", dmEraName, v.dmEra.Kernel, v.dmEra.MajMin)
}

// describeMount names the filesystem that mount v shows and the device it is
// on, for error messages.
func describeMount(v *mountInfoEntry) string {
	if v == nil {
		return "no mount"
	}

	return fmt.Sprintf("%s %s (device %s, root %s)", v.FSType, v.Source, v.MajMin, v.Root)
}

// propagationHint tells how schelk's mount reaches a container, for errors
// about a volume that is not visible.
func propagationHint(mountPoint string) string {
	return fmt.Sprintf("when benchmarkoor runs in a container, schelk's mount must propagate into it, "+
		"e.g. through an rslave bind of %q", mountPoint)
}

// SchelkLockWait bounds how long EnsureSchelkMounted waits for another schelk
// process to release the state lock before giving up.
const (
	SchelkLockWait     = 10 * time.Minute
	schelkLockPollWait = 15 * time.Second
)

// schelkLockHeld reports whether schelk failed only because another process
// holds the state lock. That is transient and clears on its own, unlike the
// mount errors we want to surface immediately. Matching is deliberately narrow:
// naming the lock file is not enough, since an unwritable or missing lock path
// reports it too and would then be retried for the whole budget instead of
// surfacing.
func schelkLockHeld(output []byte) bool {
	return bytes.Contains(output, []byte("Another schelk process is already running")) ||
		bytes.Contains(output, []byte("EAGAIN"))
}

// mountWaitingForLock runs `schelk mount`, retrying while the state lock is
// held elsewhere. Runners serialise schelk work through a single flock, so a
// concurrent promote or recover makes mount fail with EAGAIN; treating that as
// fatal throws away a multi-hour benchmark job over a condition that resolves
// itself. Every other failure still returns on the first attempt.
func mountWaitingForLock(
	ctx context.Context,
	log logrus.FieldLogger,
	bin string,
	poll time.Duration,
) error {
	deadline := time.Now().Add(SchelkLockWait)

	for attempt := 1; ; attempt++ {
		output, err := RunSchelk(ctx, log, "mount", "-y")
		if err == nil {
			return nil
		}

		if !schelkLockHeld(output) || time.Now().After(deadline) {
			return fmt.Errorf("`%s mount` failed: %w (output: %s)",
				bin, err, strings.TrimSpace(string(output)))
		}

		if log != nil {
			log.WithFields(logrus.Fields{"attempt": attempt, "retry_in": poll}).
				Warn("schelk state lock held by another process; waiting")
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// RestoreSchelk restores the schelk scratch volume to the virgin baseline AND
// mounts it, via `schelk restore` (= recover + mount). Unlike EnsureSchelkMounted
// (mount only), it discards any dirty scratch state first, so a caller that
// advances the volume always starts from a clean baseline. `restore` also
// repairs an inconsistent post-crash state that plain `mount` would refuse, so
// no separate consistency pre-check is needed. It errors unless schelk's state
// and the mount table then both show the volume at its mount point.
func RestoreSchelk(ctx context.Context, log logrus.FieldLogger) error {
	return newSchelkMounter(log).restoreBaseline(ctx)
}

// restoreBaseline runs `schelk restore` and verifies the volume is visible.
func (m *schelkMounter) restoreBaseline(ctx context.Context) error {
	state, err := m.readState()
	if err != nil {
		return err
	}

	if state.MountPoint == "" {
		return fmt.Errorf("schelk state has no mount_point — run `schelk init-new` or `schelk init-from` first")
	}

	if err := m.restore(ctx); err != nil {
		return err
	}

	return m.verifyVisible("restore")
}

// SchelkPromote persists the current scratch contents as the new virgin
// baseline via `schelk promote`, so subsequent recover/restore reset to it.
func SchelkPromote(ctx context.Context, log logrus.FieldLogger) error {
	output, err := RunSchelk(ctx, log, "promote", "-y")
	if err != nil {
		return fmt.Errorf("`%s promote` failed: %w (output: %s)",
			SchelkBinary(), err, strings.TrimSpace(string(output)))
	}

	return nil
}

// IsMountedAt reports whether the given mount point appears as a mount
// in /proc/mounts. The schelk state's is_mounted flag is unreliable
// after a crash, so we consult the kernel directly.
func IsMountedAt(mountPoint string) (bool, error) {
	file, err := os.Open("/proc/mounts")
	if err != nil {
		return false, fmt.Errorf("opening /proc/mounts: %w", err)
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && fields[1] == mountPoint {
			return true, nil
		}
	}

	return false, scanner.Err()
}
