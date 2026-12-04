// Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//      http://www.apache.org/licenses/LICENSE-2.0
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gofsutil

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTargetDevice = "/dev/sdx"

// ---- test helpers -----------------------------------------------------------

type xfsCall struct {
	name   string
	args   []string
	ctxErr error
}

func (c xfsCall) String() string {
	return strings.TrimSpace(c.name + " " + strings.Join(c.args, " "))
}

type fakeXFSExec struct {
	mu    sync.Mutex
	calls []xfsCall
}

func (f *fakeXFSExec) all() []xfsCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]xfsCall{}, f.calls...)
}

func (f *fakeXFSExec) named(name string) []xfsCall {
	var out []xfsCall
	for _, c := range f.all() {
		if c.name == name {
			out = append(out, c)
		}
	}
	return out
}

// targetMkfsCalls returns mkfs calls whose last argument is the target device
// (as opposed to the capability probe's scratch images).
func (f *fakeXFSExec) targetMkfsCalls() []xfsCall {
	var out []xfsCall
	for _, c := range f.all() {
		if strings.HasPrefix(c.name, "mkfs.") && len(c.args) > 0 && c.args[len(c.args)-1] == testTargetDevice {
			out = append(out, c)
		}
	}
	return out
}

type xfsHandler func(ctx context.Context, name string, args []string) ([]byte, error)

// setupFakeXFSExec replaces xfsExecFn, points the probe at a test directory and
// clears the capability cache; everything is restored when the test ends.
func setupFakeXFSExec(t *testing.T, handler xfsHandler) *fakeXFSExec {
	t.Helper()
	fake := &fakeXFSExec{}
	origExec, origDir := xfsExecFn, xfsProbeTempDir
	xfsProbeTempDir = t.TempDir()
	resetXFSCapabilityCache()
	xfsExecFn = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		fake.mu.Lock()
		fake.calls = append(fake.calls, xfsCall{name: name, args: append([]string{}, args...), ctxErr: ctx.Err()})
		fake.mu.Unlock()
		if handler == nil {
			return nil, nil
		}
		return handler(ctx, name, args)
	}
	t.Cleanup(func() {
		xfsExecFn = origExec
		xfsProbeTempDir = origDir
		resetXFSCapabilityCache()
	})
	return fake
}

func notFound(name string) error {
	return &exec.Error{Name: name, Err: exec.ErrNotFound}
}

var errExit32 = errors.New("exit status 32")

// probeBehaviour drives the fake for the capability probe; commands that are
// not part of the probe are passed to next.
type probeBehaviour struct {
	v4MkfsErr, v4MountErr error
	v5MkfsErr, v5MountErr error
	umountErr             error
	losetupOut            string
	losetupErr            error
	next                  xfsHandler
}

func (b probeBehaviour) handler() xfsHandler {
	return func(ctx context.Context, name string, args []string) ([]byte, error) {
		last := ""
		if len(args) > 0 {
			last = args[len(args)-1]
		}
		switch name {
		case "mkfs.xfs":
			switch {
			case strings.HasSuffix(last, "v4.img"):
				return nil, b.v4MkfsErr
			case strings.HasSuffix(last, "v5.img"):
				return nil, b.v5MkfsErr
			}
		case "mount":
			switch image := args[len(args)-2]; {
			case strings.HasSuffix(image, "v4.img"):
				return nil, b.v4MountErr
			case strings.HasSuffix(image, "v5.img"):
				return nil, b.v5MountErr
			}
		case "umount":
			return nil, b.umountErr
		case "losetup":
			if args[0] == "-j" {
				return []byte(b.losetupOut), b.losetupErr
			}
			return nil, nil
		}
		if b.next != nil {
			return b.next(ctx, name, args)
		}
		return nil, nil
	}
}

func assertProbeDirRemoved(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(xfsProbeTempDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "probe directory, images and mount points must be removed")
}

func noMkfsDryRun(t *testing.T, fake *fakeXFSExec) {
	t.Helper()
	for _, c := range fake.all() {
		if strings.HasPrefix(c.name, "mkfs") {
			assert.NotContains(t, c.args, "-N", "mkfs dry-run must never be used: %s", c)
		}
	}
}

// ---- seam -------------------------------------------------------------------

func TestDefaultXFSExec(t *testing.T) {
	out, err := defaultXFSExec(context.Background(), "sh", "-c", "echo crc=1")
	require.NoError(t, err)
	assert.Equal(t, "crc=1\n", string(out))
}

func TestExitStatus(t *testing.T) {
	assert.Equal(t, 0, exitStatus(nil))
	assert.Equal(t, -1, exitStatus(errors.New("not an exit error")))
	err := exec.Command("sh", "-c", "exit 32").Run()
	assert.Equal(t, 32, exitStatus(err))
}

// ---- GetXFSFormatVersion (ER FR-1.1) ---------------------------------------

func TestGetXFSFormatVersion(t *testing.T) {
	v5Out := "versionnum [0xb4b5+0x18a] = V5,NLINK,DIRV2,ALIGN,LOGV2,EXTFLG,MOREBITS,ATTR2,LAZYSBCOUNT,PROJID32BIT,CRC,FTYPE,FINOBT,SPARSE_INODES,REFLINK\n"
	v4Out := "versionnum [0xb4a4+0x8a] = V4,NLINK,DIRV2,ALIGN,LOGV2,EXTFLG,MOREBITS,ATTR2,LAZYSBCOUNT,PROJID32BIT,FTYPE\n"
	tests := []struct {
		name       string
		device     string
		out        string
		execErr    error
		want       string
		wantErrSub string
		wantNoExec bool
	}{
		{name: "Detect V5 formatted device (AC-008)", device: "/dev/sda", out: v5Out, want: "v5"},
		{name: "Detect V4 formatted device (AC-007)", device: "/dev/sdb", out: v4Out, want: "v4"},
		{
			name: "Non-XFS device", device: "/dev/sdc",
			out:     "xfs_db: /dev/sdc is not a valid XFS filesystem (unexpected SB magic number 0x00000000)\n",
			execErr: errors.New("exit status 1"), wantErrSub: "not XFS",
		},
		{name: "no versionnum line", device: "/dev/sdc", out: "magicnum = 0x58465342\n", wantErrSub: "not XFS"},
		{name: "xfs_db not available (AC-018)", device: "/dev/sda", execErr: notFound("xfs_db"), wantErrSub: "xfs_db"},
		{name: "empty device", device: "", wantErrSub: "empty", wantNoExec: true},
		{name: "root path rejected", device: "/", wantErrSub: "invalid", wantNoExec: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := setupFakeXFSExec(t, func(_ context.Context, _ string, _ []string) ([]byte, error) {
				return []byte(tt.out), tt.execErr
			})
			got, err := (&FS{}).GetXFSFormatVersion(context.Background(), tt.device)
			if tt.wantErrSub != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrSub)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
			if tt.wantNoExec {
				assert.Empty(t, fake.all())
				return
			}
			require.Len(t, fake.all(), 1)
			assert.Equal(t, "xfs_db -r -c version "+filepath.Clean(tt.device), fake.all()[0].String())
		})
	}
}

// ---- DetectNodeXFSCapability (ER FR-1.2) -----------------------------------

func TestDetectNodeXFSCapabilityV4CapableKernel(t *testing.T) {
	var imageSize int64
	var dirMode os.FileMode
	var dirName string
	b := probeBehaviour{}
	inner := b.handler()
	fake := setupFakeXFSExec(t, func(ctx context.Context, name string, args []string) ([]byte, error) {
		if name == "mkfs.xfs" {
			image := args[len(args)-1]
			info, err := os.Stat(image)
			require.NoError(t, err)
			imageSize = info.Size()
			dirInfo, err := os.Stat(filepath.Dir(image))
			require.NoError(t, err)
			dirMode = dirInfo.Mode().Perm()
			dirName = filepath.Base(filepath.Dir(image))
		}
		return inner(ctx, name, args)
	})

	capability, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &XFSCapability{SupportsV4: true, SupportsV5: true}, capability)

	calls := fake.all()
	require.Len(t, calls, 4, "%v", calls)
	dir := filepath.Join(xfsProbeTempDir, dirName)
	assert.Equal(t, "mkfs.xfs -q -f -m crc=0 -n ftype=1 "+filepath.Join(dir, "v4.img"), calls[0].String())
	assert.Equal(t, "mount -t xfs -o loop,ro,nouuid,nodev,nosuid,noexec "+filepath.Join(dir, "v4.img")+" "+filepath.Join(dir, "v4-mnt"), calls[1].String())
	assert.Equal(t, "umount "+filepath.Join(dir, "v4-mnt"), calls[2].String())
	assert.Equal(t, "losetup -j "+filepath.Join(dir, "v4.img"), calls[3].String())
	assert.Equal(t, int64(350<<20), imageSize)
	assert.Equal(t, os.FileMode(0o700), dirMode)
	assert.True(t, strings.HasPrefix(dirName, "gofsutil-xfsprobe-"), dirName)
	assertProbeDirRemoved(t)
	noMkfsDryRun(t, fake)
}

func TestDetectNodeXFSCapabilityV5OnlyKernel(t *testing.T) {
	// userspace mkfs.xfs creates V4 metadata, but the kernel refuses to mount it (AC-003)
	fake := setupFakeXFSExec(t, probeBehaviour{v4MountErr: errExit32}.handler())

	capability, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &XFSCapability{SupportsV4: false, SupportsV5: true}, capability)

	mkfs := fake.named("mkfs.xfs")
	require.Len(t, mkfs, 2)
	assert.Equal(t, []string{"-q", "-f", "-m", "crc=0", "-n", "ftype=1"}, mkfs[0].args[:6])
	assert.Equal(t, []string{"-q", "-f"}, mkfs[1].args[:2])
	assert.Len(t, mkfs[1].args, 3, "V5 control must not request V4: %v", mkfs[1].args)
	assert.True(t, strings.HasSuffix(mkfs[1].args[2], "v5.img"), "V5 control uses a fresh image")
	assert.Len(t, fake.named("umount"), 1, "only the successful V5 mount is unmounted")
	assert.Len(t, fake.named("losetup"), 2, "leftover loop check after both mount attempts")
	assertProbeDirRemoved(t)
	noMkfsDryRun(t, fake)
}

func TestDetectNodeXFSCapabilityMkfsRefusesV4(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{v4MkfsErr: errors.New("exit status 1")}.handler())

	capability, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &XFSCapability{SupportsV4: false, SupportsV5: true}, capability)
	assert.Len(t, fake.named("mount"), 1, "no V4 mount after mkfs refused V4")
	assertProbeDirRemoved(t)
}

func TestDetectNodeXFSCapabilityUnknown(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{v4MountErr: errExit32, v5MountErr: errors.New("loop device unavailable")}.handler())

	capability, err := DetectNodeXFSCapability(context.Background())
	assert.Nil(t, capability)
	require.ErrorIs(t, err, ErrXFSCapabilityUnknown)
	assert.Contains(t, err.Error(), "V4 probe")
	assert.Contains(t, err.Error(), "loop device unavailable")
	assertProbeDirRemoved(t)

	// errors are not cached: the next call probes again
	before := len(fake.all())
	_, err = DetectNodeXFSCapability(context.Background())
	assert.ErrorIs(t, err, ErrXFSCapabilityUnknown)
	assert.Greater(t, len(fake.all()), before)
}

func TestDetectNodeXFSCapabilityMkfsMissing(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{v4MkfsErr: notFound("mkfs.xfs"), v5MkfsErr: notFound("mkfs.xfs")}.handler())

	_, err := DetectNodeXFSCapability(context.Background())
	require.ErrorIs(t, err, ErrXFSCapabilityUnknown)
	assert.Contains(t, err.Error(), "mkfs.xfs not found")
	assert.Len(t, fake.named("mkfs.xfs"), 1, "V5 control is not run when mkfs.xfs is missing")
	assertProbeDirRemoved(t)
}

func TestDetectNodeXFSCapabilityProbeDirectoryError(t *testing.T) {
	fake := setupFakeXFSExec(t, nil)
	xfsProbeTempDir = filepath.Join(t.TempDir(), "does-not-exist")

	_, err := DetectNodeXFSCapability(context.Background())
	require.ErrorIs(t, err, ErrXFSCapabilityUnknown)
	assert.Empty(t, fake.all())
}

func TestDetectNodeXFSCapabilityLeftoverLoopDetached(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{losetupOut: "/dev/loop3: []: (/tmp/gofsutil-xfsprobe-1/v4.img)\nbogus line\n"}.handler())

	capability, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.True(t, capability.SupportsV4)
	var detached []string
	for _, c := range fake.named("losetup") {
		if c.args[0] == "-d" {
			detached = append(detached, c.args[1])
		}
	}
	assert.Equal(t, []string{"/dev/loop3"}, detached)
}

func TestDetectNodeXFSCapabilityCleanupFailuresDoNotChangeResult(t *testing.T) {
	failDetach := func(inner xfsHandler) xfsHandler {
		return func(ctx context.Context, name string, args []string) ([]byte, error) {
			if name == "losetup" && args[0] == "-d" {
				return nil, errors.New("detach failed")
			}
			return inner(ctx, name, args)
		}
	}
	tests := []struct {
		name    string
		handler xfsHandler
	}{
		{name: "losetup missing", handler: probeBehaviour{losetupErr: notFound("losetup")}.handler()},
		{name: "umount fails", handler: probeBehaviour{umountErr: errors.New("target is busy")}.handler()},
		{name: "loop detach fails", handler: failDetach(probeBehaviour{losetupOut: "/dev/loop7: []: (x)\n"}.handler())},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupFakeXFSExec(t, tt.handler)
			capability, err := DetectNodeXFSCapability(context.Background())
			require.NoError(t, err)
			assert.Equal(t, &XFSCapability{SupportsV4: true, SupportsV5: true}, capability)
			assertProbeDirRemoved(t)
		})
	}
}

func TestDetectNodeXFSCapabilityContextCancelled(t *testing.T) {
	t.Run("cancelled before the probe", func(t *testing.T) {
		fake := setupFakeXFSExec(t, func(ctx context.Context, _ string, _ []string) ([]byte, error) {
			return nil, ctx.Err()
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := DetectNodeXFSCapability(ctx)
		require.ErrorIs(t, err, ErrXFSCapabilityUnknown)
		assert.Contains(t, err.Error(), context.Canceled.Error())
		assert.Len(t, fake.named("mkfs.xfs"), 1, "V5 control is not run after cancellation")
		assertProbeDirRemoved(t)
	})

	t.Run("cancelled while mounted: cleanup still runs", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inner := probeBehaviour{}.handler()
		fake := setupFakeXFSExec(t, func(c context.Context, name string, args []string) ([]byte, error) {
			if name == "mount" {
				cancel()
			}
			return inner(c, name, args)
		})

		_, err := DetectNodeXFSCapability(ctx)
		require.NoError(t, err)
		umount := fake.named("umount")
		require.Len(t, umount, 1)
		assert.NoError(t, umount[0].ctxErr, "cleanup must not use the cancelled context")
		losetup := fake.named("losetup")
		require.Len(t, losetup, 1)
		assert.NoError(t, losetup[0].ctxErr)
		assertProbeDirRemoved(t)
	})
}

func TestDetectNodeXFSCapabilityCached(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{v4MountErr: errExit32}.handler())

	first, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	probeCalls := len(fake.all())

	second, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Len(t, fake.all(), probeCalls, "cached result must not run the probe again")

	// callers cannot modify the cached value
	second.SupportsV4 = true
	third, err := DetectNodeXFSCapability(context.Background())
	require.NoError(t, err)
	assert.False(t, third.SupportsV4)
}

func TestDetectNodeXFSCapabilityConcurrentCallersShareOneProbe(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{}.handler())

	var wg sync.WaitGroup
	results := make([]*XFSCapability, 10)
	errs := make([]error, 10)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = DetectNodeXFSCapability(context.Background())
		}(i)
	}
	wg.Wait()

	for i := range results {
		require.NoError(t, errs[i])
		assert.True(t, results[i].SupportsV4)
	}
	assert.Len(t, fake.named("mkfs.xfs"), 1, "exactly one probe for concurrent callers")
}

func TestCreateSparseFileExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "img")
	require.NoError(t, createSparseFile(path, 1<<20))
	assert.Error(t, createSparseFile(path, 1<<20), "an existing file must not be reused")
}

// ---- FormatWithResult (ER FR-1.3) ------------------------------------------

const (
	mkfsV5Output = "meta-data=/dev/sdx isize=512 agcount=4\n         =                       crc=1        finobt=1, sparse=1\n"
	mkfsV4Output = "meta-data=/dev/sdx isize=256 agcount=4\n         =                       crc=0        finobt=0, sparse=0\n"
)

func targetMkfs(out string, err error) xfsHandler {
	return func(_ context.Context, name string, args []string) ([]byte, error) {
		if strings.HasPrefix(name, "mkfs.") && args[len(args)-1] == testTargetDevice {
			return []byte(out), err
		}
		return nil, nil
	}
}

func noDiscardCtx() context.Context {
	return context.WithValue(context.Background(), ContextKey(NoDiscard), NoDiscard)
}

func TestFormatWithResultDefaultAndExplicitV5(t *testing.T) {
	for _, opts := range [][]string{nil, {"xfsFormatVersion:v5"}} {
		t.Run(strings.Join(opts, ","), func(t *testing.T) {
			fake := setupFakeXFSExec(t, targetMkfs(mkfsV5Output, nil))

			result, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", opts...)
			require.NoError(t, err)
			assert.Equal(t, &XFSFormatResult{Version: "v5"}, result)
			require.Len(t, fake.all(), 1, "no probe on the default path: %v", fake.all())
			assert.Equal(t, "mkfs.xfs "+testTargetDevice, fake.all()[0].String())
		})
	}
}

func TestFormatWithResultDefaultPathVersionFromOutput(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want *XFSFormatResult
	}{
		{name: "V4-only node (AC-015)", out: mkfsV4Output, want: &XFSFormatResult{Version: "v4", Warning: ErrXFSv4Deprecated}},
		{name: "unparseable output", out: "done\n", want: &XFSFormatResult{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupFakeXFSExec(t, targetMkfs(tt.out, nil))
			result, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
			require.NoError(t, err)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestFormatWithResultExplicitV4(t *testing.T) {
	t.Run("V4-capable kernel (AC-005)", func(t *testing.T) {
		fake := setupFakeXFSExec(t, probeBehaviour{next: targetMkfs(mkfsV4Output, nil)}.handler())

		result, err := (&FS{}).FormatWithResult(noDiscardCtx(), testTargetDevice, "/mnt/x", "xfs",
			"rw", "xfsFormatVersion:v4", "fsFormatOption:-b size=4096")
		require.NoError(t, err)
		require.NotNil(t, result)
		assert.Equal(t, "v4", result.Version)
		assert.ErrorIs(t, result.Warning, ErrXFSv4Deprecated)
		target := fake.targetMkfsCalls()
		require.Len(t, target, 1)
		assert.Equal(t, "mkfs.xfs -m crc=0 -n ftype=1 -b size=4096 -K "+testTargetDevice, target[0].String())
		noMkfsDryRun(t, fake)
	})

	t.Run("V5-only kernel (AC-003)", func(t *testing.T) {
		fake := setupFakeXFSExec(t, probeBehaviour{v4MountErr: errExit32, next: targetMkfs(mkfsV4Output, nil)}.handler())

		result, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", "xfsFormatVersion:v4")
		assert.Nil(t, result)
		assert.ErrorIs(t, err, ErrXFSv4Unsupported)
		assert.Empty(t, fake.targetMkfsCalls(), "mkfs.xfs must not be invoked on the target device")
	})

	t.Run("capability unknown (AC-018)", func(t *testing.T) {
		fake := setupFakeXFSExec(t, probeBehaviour{v4MountErr: errExit32, v5MountErr: errExit32, next: targetMkfs(mkfsV4Output, nil)}.handler())

		result, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", "xfsFormatVersion:v4")
		assert.Nil(t, result)
		assert.ErrorIs(t, err, ErrXFSCapabilityUnknown)
		assert.Empty(t, fake.targetMkfsCalls(), "mkfs.xfs must not be invoked on the target device")
	})

	t.Run("capability probed once across formats", func(t *testing.T) {
		fake := setupFakeXFSExec(t, probeBehaviour{next: targetMkfs(mkfsV4Output, nil)}.handler())
		for i := 0; i < 2; i++ {
			_, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", "xfsFormatVersion:v4")
			require.NoError(t, err)
		}
		assert.Len(t, fake.named("mount"), 1, "probe runs once per process")
		assert.Len(t, fake.targetMkfsCalls(), 2)
	})
}

func TestFormatWithResultRejectsRawV4Flags(t *testing.T) {
	tests := []struct {
		name string
		opts []string
	}{
		{name: "-m crc=0 without version", opts: []string{"fsFormatOption:-m crc=0"}},
		{name: "-mcrc=0 with v5", opts: []string{"xfsFormatVersion:v5", "fsFormatOption:-mcrc=0"}},
		{name: "-m finobt=0,crc=0 with v4", opts: []string{"fsFormatOption:-m finobt=0,crc=0", "xfsFormatVersion:v4"}},
		{name: "conflicting crc=1 with v4", opts: []string{"xfsFormatVersion:v4", "fsFormatOption:-m crc=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := setupFakeXFSExec(t, nil)
			_, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", tt.opts...)
			assert.ErrorIs(t, err, ErrXFSv4FormatOptionRejected)
			assert.Empty(t, fake.all(), "neither the probe nor mkfs may run")
		})
	}
}

func TestFormatWithResultInvalidVersion(t *testing.T) {
	fake := setupFakeXFSExec(t, nil)
	_, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", "xfsFormatVersion:V4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"v4"`)
	assert.Empty(t, fake.all())
}

func TestFormatWithResultNonXFSIgnoresXFSRules(t *testing.T) {
	fake := setupFakeXFSExec(t, targetMkfs("", nil))

	result, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "ext4",
		"xfsFormatVersion:V4", "fsFormatOption:-m 1")
	require.NoError(t, err)
	assert.Equal(t, &XFSFormatResult{}, result)
	require.Len(t, fake.all(), 1)
	assert.Equal(t, "mkfs.ext4 -m 1 "+testTargetDevice, fake.all()[0].String())
}

func TestFormatAppliesFSFormatOption(t *testing.T) {
	fake := setupFakeXFSExec(t, targetMkfs(mkfsV5Output, nil))

	err := (&FS{}).Format(context.Background(), testTargetDevice, "/mnt/x", "xfs", "rw", "fsFormatOption:-b size=4096")
	require.NoError(t, err)
	require.Len(t, fake.all(), 1)
	assert.Equal(t, "mkfs.xfs -b size=4096 "+testTargetDevice, fake.all()[0].String())
}

func TestFormatDefaultsToExt4WithNoDiscard(t *testing.T) {
	fake := setupFakeXFSExec(t, targetMkfs("", nil))

	require.NoError(t, (&FS{}).Format(noDiscardCtx(), testTargetDevice, "/mnt/x", ""))
	assert.Equal(t, "mkfs.ext4 -F -E nodiscard "+testTargetDevice, fake.all()[0].String())
}

func TestFormatWithResultMkfsFailure(t *testing.T) {
	t.Run("mkfs fails: error names mkfs and includes output (D4)", func(t *testing.T) {
		cause := errors.New("exit status 1")
		setupFakeXFSExec(t, targetMkfs("mkfs.xfs: /dev/sdx appears to contain a partition table", cause))

		_, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
		require.ErrorIs(t, err, cause)
		assert.Contains(t, err.Error(), "mkfs.xfs failed")
		assert.Contains(t, err.Error(), "appears to contain a partition table")

		legacyErr := (&FS{}).Format(context.Background(), testTargetDevice, "/mnt/x", "xfs")
		assert.Equal(t, err.Error(), legacyErr.Error(), "Format returns the same error as FormatWithResult")
	})

	t.Run("mkfs missing: error names the binary (NFR-2, AC-024)", func(t *testing.T) {
		setupFakeXFSExec(t, targetMkfs("", notFound("mkfs.xfs")))

		_, err := (&FS{}).FormatWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
		require.ErrorIs(t, err, exec.ErrNotFound)
		assert.Contains(t, err.Error(), "mkfs.xfs")
	})
}

func TestFormatWithResultInvalidArgs(t *testing.T) {
	fake := setupFakeXFSExec(t, nil)
	_, err := (&FS{}).FormatWithResult(context.Background(), "/", "/mnt/x", "xfs")
	assert.Error(t, err)
	_, err = (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "btrfs")
	assert.Error(t, err)
	assert.Empty(t, fake.all())
}

// ---- FormatAndMountWithResult and Mount ------------------------------------

// setupFakeMount replaces doMountFunc; results[i] is returned for the i-th
// mount call (nil when exhausted). It returns the recorded option lists.
func setupFakeMount(t *testing.T, results ...error) *[][]string {
	t.Helper()
	orig := doMountFunc
	var calls [][]string
	doMountFunc = func(_ *FS, _ context.Context, _, _, _, _ string, opts ...string) error {
		calls = append(calls, append([]string{}, opts...))
		if len(calls) <= len(results) {
			return results[len(calls)-1]
		}
		return nil
	}
	t.Cleanup(func() { doMountFunc = orig })
	return &calls
}

// setupDiskFormat makes getDiskFormat report fsType ("" for unformatted).
func setupDiskFormat(t *testing.T, fsType string) {
	t.Helper()
	orig := getExecCommandCombinedOutput
	getExecCommandCombinedOutput = func(_ string, _ ...string) ([]byte, error) {
		return []byte(fsType + "\n"), nil
	}
	t.Cleanup(func() { getExecCommandCombinedOutput = orig })
}

func assertNoInternalTokens(t *testing.T, mountCalls [][]string) {
	t.Helper()
	for _, opts := range mountCalls {
		for _, opt := range opts {
			assert.False(t, strings.HasPrefix(opt, FSFormatOptionPrefix) || strings.HasPrefix(opt, XFSFormatVersionPrefix),
				"internal token reached mount(8): %v", opts)
		}
	}
}

func TestFormatAndMountWithResultFormattedDiskNeverProbes(t *testing.T) {
	fake := setupFakeXFSExec(t, nil)
	mounts := setupFakeMount(t)

	result, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs",
		"xfsFormatVersion:v4", "nouuid", "fsFormatOption:-L MyVolume")
	require.NoError(t, err)
	assert.Equal(t, &XFSFormatResult{}, result)
	assert.Empty(t, fake.all(), "an already-formatted disk is mounted without probing or mkfs")
	require.Len(t, *mounts, 1)
	assert.Equal(t, []string{"nouuid", "defaults"}, (*mounts)[0])
}

func TestFormatAndMountWithResultUnformattedV4(t *testing.T) {
	fake := setupFakeXFSExec(t, probeBehaviour{next: targetMkfs(mkfsV4Output, nil)}.handler())
	mounts := setupFakeMount(t, errors.New("wrong fs type"))
	setupDiskFormat(t, "")

	result, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs",
		"fsFormatOption:-L MyVolume", "nouuid", "xfsFormatVersion:v4")
	require.NoError(t, err)
	assert.Equal(t, "v4", result.Version)
	assert.ErrorIs(t, result.Warning, ErrXFSv4Deprecated)
	target := fake.targetMkfsCalls()
	require.Len(t, target, 1)
	assert.Equal(t, "mkfs.xfs -m crc=0 -n ftype=1 -L MyVolume "+testTargetDevice, target[0].String())
	assert.Len(t, fake.named("mount"), 1, "one probe mount")
	require.Len(t, *mounts, 2)
	assertNoInternalTokens(t, *mounts)
}

func TestFormatAndMountWithResultUnformattedDefault(t *testing.T) {
	fake := setupFakeXFSExec(t, targetMkfs(mkfsV5Output, nil))
	mounts := setupFakeMount(t, errors.New("wrong fs type"))
	setupDiskFormat(t, "")

	result, err := (&FS{}).FormatAndMountWithResult(noDiscardCtx(), testTargetDevice, "/mnt/x", "xfs", "fsFormatOption:-b size=4096")
	require.NoError(t, err)
	assert.Equal(t, &XFSFormatResult{Version: "v5"}, result)
	require.Len(t, fake.all(), 1)
	assert.Equal(t, "mkfs.xfs -b size=4096 -K "+testTargetDevice, fake.all()[0].String())
	require.Len(t, *mounts, 2)
	assertNoInternalTokens(t, *mounts)
}

func TestFormatAndMountWithResultMkfsFailureIsReturned(t *testing.T) {
	// D2: a failed mkfs is returned instead of retrying the mount
	cause := errors.New("exit status 1")
	setupFakeXFSExec(t, targetMkfs("mkfs.xfs: cannot open /dev/sdx: Device or resource busy", cause))
	mounts := setupFakeMount(t,
		errors.New("wrong fs type"),
		errors.New("wrong fs type"),
	)
	setupDiskFormat(t, "")

	_, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
	require.ErrorIs(t, err, cause)
	assert.Contains(t, err.Error(), "mkfs.xfs failed")
	assert.Contains(t, err.Error(), "Device or resource busy")
	assert.Len(t, *mounts, 1, "no mount retry after mkfs failed")

	legacyErr := (&FS{}).FormatAndMount(context.Background(), testTargetDevice, "/mnt/x", "xfs")
	require.Error(t, legacyErr)
	assert.Contains(t, legacyErr.Error(), "mkfs.xfs failed")
}

func TestFormatAndMountWithResultMkfsMissing(t *testing.T) {
	setupFakeXFSExec(t, targetMkfs("", notFound("mkfs.xfs")))
	setupFakeMount(t, errors.New("wrong fs type"))
	setupDiskFormat(t, "")

	_, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
	require.ErrorIs(t, err, exec.ErrNotFound)
	assert.Contains(t, err.Error(), "mkfs.xfs")
}

func TestFormatAndMountWithResultRemountFails(t *testing.T) {
	setupFakeXFSExec(t, targetMkfs(mkfsV5Output, nil))
	setupFakeMount(t, errors.New("wrong fs type"), errors.New("mount failed again"))
	setupDiskFormat(t, "")

	result, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
	assert.Nil(t, result)
	assert.EqualError(t, err, "mount failed again")
}

func TestFormatAndMountWithResultExistingFilesystem(t *testing.T) {
	t.Run("same fs type returns the mount error", func(t *testing.T) {
		fake := setupFakeXFSExec(t, nil)
		setupFakeMount(t, errors.New("mount failed"))
		setupDiskFormat(t, "xfs")

		_, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs", "xfsFormatVersion:v4")
		assert.EqualError(t, err, "mount failed")
		assert.Empty(t, fake.all(), "an existing file system is never re-formatted or probed")
	})

	t.Run("different fs type", func(t *testing.T) {
		setupFakeXFSExec(t, nil)
		setupFakeMount(t, errors.New("mount failed"))
		setupDiskFormat(t, "ext4")

		_, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already contains ext4")
	})

	t.Run("disk format cannot be determined", func(t *testing.T) {
		setupFakeXFSExec(t, nil)
		setupFakeMount(t, errors.New("mount failed"))
		orig := getExecCommandCombinedOutput
		getExecCommandCombinedOutput = func(_ string, _ ...string) ([]byte, error) {
			return nil, errors.New("lsblk failed")
		}
		t.Cleanup(func() { getExecCommandCombinedOutput = orig })

		_, err := (&FS{}).FormatAndMountWithResult(context.Background(), testTargetDevice, "/mnt/x", "xfs")
		assert.EqualError(t, err, "lsblk failed")
	})
}

func TestMountStripsInternalTokens(t *testing.T) {
	// PowerFlex passes the same option list to Format and Mount (impact D-2)
	mounts := setupFakeMount(t)

	err := (&FS{}).Mount(context.Background(), testTargetDevice, "/mnt/x", "xfs",
		"fsFormatOption:-L MyVolume", "ro", "xfsFormatVersion:v5", "nouuid")
	require.NoError(t, err)
	require.Len(t, *mounts, 1)
	assert.Equal(t, []string{"ro", "nouuid"}, (*mounts)[0])
}

func TestPackageXFSWrappers(t *testing.T) {
	fake := setupFakeXFSExec(t, func(_ context.Context, name string, args []string) ([]byte, error) {
		if name == "xfs_db" {
			return []byte("versionnum [0xb4b5] = V5,CRC\n"), nil
		}
		return targetMkfs(mkfsV5Output, nil)(context.Background(), name, args)
	})
	setupFakeMount(t)
	ctx := context.Background()

	version, err := GetXFSFormatVersion(ctx, testTargetDevice)
	require.NoError(t, err)
	assert.Equal(t, "v5", version)

	result, err := FormatWithResult(ctx, testTargetDevice, "/mnt/x", "xfs")
	require.NoError(t, err)
	assert.Equal(t, "v5", result.Version)

	result, err = FormatAndMountWithResult(ctx, testTargetDevice, "/mnt/x", "xfs")
	require.NoError(t, err)
	assert.Equal(t, &XFSFormatResult{}, result)

	assert.Len(t, fake.named("xfs_db"), 1)
}
