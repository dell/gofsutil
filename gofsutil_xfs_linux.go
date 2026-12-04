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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/dell/csmlog"
)

const (
	// xfsProbeImageSize is the sparse scratch image size. xfsprogs >= 5.19
	// refuses to create file systems smaller than 300 MB.
	xfsProbeImageSize = 350 << 20
	// xfsProbeDirPrefix names the driver-owned probe directory (mode 0700).
	xfsProbeDirPrefix = "gofsutil-xfsprobe-"
	// xfsProbeMountOptions are the only options used for the scratch mount.
	xfsProbeMountOptions = "loop,ro,nouuid,nodev,nosuid,noexec"
	// xfsProbeCleanupTimeout bounds each cleanup command; cleanup runs even
	// when the caller's context has been cancelled.
	xfsProbeCleanupTimeout = 30 * time.Second
)

// xfsExecFn is the mockable function used to run every command issued by the
// XFS-aware code paths (mkfs, xfs_db, and the capability probe's mount, umount
// and losetup). It can be overridden in tests.
var xfsExecFn = defaultXFSExec

func defaultXFSExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput() // #nosec G204
}

var (
	// xfsProbeTempDir is the parent directory of the probe directory; empty
	// means os.TempDir(). It can be overridden in tests.
	xfsProbeTempDir = ""

	xfsCapabilityMu    sync.Mutex
	xfsCapabilityCache *XFSCapability
)

// resetXFSCapabilityCache clears the cached capability (tests only).
func resetXFSCapabilityCache() {
	xfsCapabilityMu.Lock()
	defer xfsCapabilityMu.Unlock()
	xfsCapabilityCache = nil
}

// exitStatus returns 0 for a nil error, the process exit code for an
// *exec.ExitError, and -1 otherwise.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// getXFSFormatVersion reads the XFS superblock of an unmounted device.
func (fs *FS) getXFSFormatVersion(ctx context.Context, device string) (string, error) {
	if device == "" {
		return "", errors.New("device cannot be empty")
	}
	path := filepath.Clean(device)
	if err := validatePath(path); err != nil {
		return "", err
	}

	out, err := xfsExecFn(ctx, "xfs_db", "-r", "-c", "version", path)
	f := log.Fields{"device": path, "exitStatus": exitStatus(err)}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("xfs_db not found: %w", err)
		}
		log.WithFields(f).WithFields(log.Fields{"output": strings.TrimSpace(string(out))}).Error("xfs_db failed")
		return "", fmt.Errorf("device %s is not XFS or is unreadable: %w; output: %s",
			path, err, strings.TrimSpace(string(out)))
	}

	version, err := parseXFSVersionnum(string(out))
	if err != nil {
		return "", fmt.Errorf("device %s is not XFS or is unreadable: %w", path, err)
	}
	log.WithFields(f).WithFields(log.Fields{"xfsFormatVersion": version}).Info("detected XFS format version")
	return version, nil
}

// detectNodeXFSCapability returns the cached capability or runs the probe.
// The mutex is held for the duration of the probe so that concurrent callers
// share a single probe. Errors are not cached.
func (fs *FS) detectNodeXFSCapability(ctx context.Context) (*XFSCapability, error) {
	xfsCapabilityMu.Lock()
	defer xfsCapabilityMu.Unlock()

	if xfsCapabilityCache != nil {
		capability := *xfsCapabilityCache
		log.WithFields(log.Fields{
			"supportsV4": capability.SupportsV4,
			"supportsV5": capability.SupportsV5,
			"cached":     true,
		}).Info("node XFS capability")
		return &capability, nil
	}

	capability, err := probeXFSCapability(ctx)
	if err != nil {
		log.WithFields(log.Fields{log.FieldError: err.Error(), "cached": false}).Error("node XFS capability could not be determined")
		return nil, err
	}
	xfsCapabilityCache = capability
	log.WithFields(log.Fields{
		"supportsV4": capability.SupportsV4,
		"supportsV5": capability.SupportsV5,
		"cached":     false,
	}).Info("node XFS capability")
	result := *capability
	return &result, nil
}

// probeXFSCapability formats a sparse scratch image as V4 and mounts it
// read-only through a loop device. If that fails, a V5 control image tells a
// V5-only kernel apart from a probe that cannot run.
func probeXFSCapability(ctx context.Context) (*XFSCapability, error) {
	dir, err := os.MkdirTemp(xfsProbeTempDir, xfsProbeDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot create probe directory: %v", ErrXFSCapabilityUnknown, err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			log.WithFields(log.Fields{"dir": dir, log.FieldError: err.Error()}).Warn("failed to remove XFS probe directory")
		}
	}()

	v4Err := runXFSProbeStep(ctx, dir, XFSFormatVersionV4, []string{"-m", "crc=0", "-n", "ftype=1"})
	if v4Err == nil {
		return &XFSCapability{SupportsV4: true, SupportsV5: true}, nil
	}
	var stepErr *xfsProbeStepError
	if errors.As(v4Err, &stepErr) && stepErr.step == "mkfs.xfs" && errors.Is(v4Err, exec.ErrNotFound) {
		return nil, fmt.Errorf("%w: mkfs.xfs not found: %v", ErrXFSCapabilityUnknown, v4Err)
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: %v", ErrXFSCapabilityUnknown, ctx.Err())
	}

	v5Err := runXFSProbeStep(ctx, dir, XFSFormatVersionV5, nil)
	if v5Err == nil {
		return &XFSCapability{SupportsV4: false, SupportsV5: true}, nil
	}
	return nil, fmt.Errorf("%w: V4 probe: %v; V5 control: %v", ErrXFSCapabilityUnknown, v4Err, v5Err)
}

// xfsProbeStepError identifies which probe command failed.
type xfsProbeStepError struct {
	step string
	err  error
	out  string
}

func (e *xfsProbeStepError) Error() string {
	return fmt.Sprintf("%s failed: %v; output: %s", e.step, e.err, e.out)
}

func (e *xfsProbeStepError) Unwrap() error { return e.err }

// runXFSProbeStep creates a fresh sparse image, formats it with the given mkfs
// flags and mounts it read-only through a loop device. The mount, any loop
// device left attached, the image and the mount directory are always released.
func runXFSProbeStep(ctx context.Context, dir, name string, mkfsFlags []string) error {
	image := filepath.Join(dir, name+".img")
	mountDir := filepath.Join(dir, name+"-mnt")
	defer func() {
		for _, path := range []string{mountDir, image} {
			if err := os.RemoveAll(path); err != nil {
				log.WithFields(log.Fields{"path": path, log.FieldError: err.Error()}).Warn("failed to remove XFS probe file")
			}
		}
	}()

	if err := createSparseFile(image, xfsProbeImageSize); err != nil {
		return fmt.Errorf("cannot create probe image: %w", err)
	}
	if err := os.Mkdir(mountDir, 0o700); err != nil {
		return fmt.Errorf("cannot create probe mount directory: %w", err)
	}

	mkfsArgs := append(append([]string{"-q", "-f"}, mkfsFlags...), image)
	out, err := xfsExecFn(ctx, "mkfs.xfs", mkfsArgs...)
	logXFSProbeStep(name, "mkfs.xfs", mkfsArgs, err)
	if err != nil {
		return &xfsProbeStepError{step: "mkfs.xfs", err: err, out: strings.TrimSpace(string(out))}
	}

	mountArgs := []string{"-t", "xfs", "-o", xfsProbeMountOptions, image, mountDir}
	out, err = xfsExecFn(ctx, "mount", mountArgs...)
	logXFSProbeStep(name, "mount", mountArgs, err)
	defer releaseXFSProbeMount(ctx, name, image, mountDir, err == nil)
	if err != nil {
		return &xfsProbeStepError{step: "mount", err: err, out: strings.TrimSpace(string(out))}
	}
	return nil
}

// releaseXFSProbeMount unmounts the scratch image (when mounted) and detaches
// any loop device still backed by it. Failures are logged and never change the
// probe result.
func releaseXFSProbeMount(ctx context.Context, name, image, mountDir string, mounted bool) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), xfsProbeCleanupTimeout)
	defer cancel()

	if mounted {
		_, err := xfsExecFn(cleanupCtx, "umount", mountDir)
		logXFSProbeStep(name, "umount", []string{mountDir}, err)
		if err != nil {
			log.WithFields(log.Fields{"mountDir": mountDir, log.FieldError: err.Error()}).Warn("failed to unmount XFS probe image")
		}
	}

	out, err := xfsExecFn(cleanupCtx, "losetup", "-j", image)
	logXFSProbeStep(name, "losetup", []string{"-j", image}, err)
	if err != nil {
		log.WithFields(log.Fields{"image": image, log.FieldError: err.Error()}).Warn("cannot check for loop devices left by the XFS probe")
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		device, _, found := strings.Cut(line, ":")
		if !found || !strings.HasPrefix(device, "/dev/loop") {
			continue
		}
		_, err := xfsExecFn(cleanupCtx, "losetup", "-d", device)
		logXFSProbeStep(name, "losetup", []string{"-d", device}, err)
		if err != nil {
			log.WithFields(log.Fields{"loopDevice": device, log.FieldError: err.Error()}).Warn("failed to detach loop device left by the XFS probe")
		}
	}
}

func logXFSProbeStep(name, command string, args []string, err error) {
	log.WithFields(log.Fields{
		"probe":      name,
		"command":    command,
		"args":       args,
		"exitStatus": exitStatus(err),
	}).Info("XFS capability probe step")
}

// createSparseFile creates a new file of the given size without writing data.
func createSparseFile(path string, size int64) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- path is inside a MkdirTemp directory
	if err != nil {
		return err
	}
	if err := file.Truncate(size); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// mkfs runs mkfs for the given file system type, applying the xfsFormatVersion
// and fsFormatOption rules, and reports the XFS format version created.
func (fs *FS) mkfs(
	ctx context.Context,
	source, fsType string,
	parsed formatOptions,
	noDiscard bool,
	f log.Fields,
) (*XFSFormatResult, error) {
	mkfsOpts := parsed.fsFormatOption
	v4Requested := false
	if fsType == "xfs" {
		if err := validateXFSFormatVersion(parsed.xfsFormatVersion); err != nil {
			return nil, err
		}
		v4Requested = parsed.xfsFormatVersion == XFSFormatVersionV4
		if err := checkXFSFormatOption(mkfsOpts, v4Requested); err != nil {
			return nil, err
		}
		if v4Requested {
			capability, err := fs.detectNodeXFSCapability(ctx)
			if err != nil {
				return nil, err
			}
			if !capability.SupportsV4 {
				return nil, ErrXFSv4Unsupported
			}
			mkfsOpts = append([]string{"-m", "crc=0", "-n", "ftype=1"}, mkfsOpts...)
		}
	}

	args := buildMkfsArgs(fsType, source, mkfsOpts, noDiscard)
	mkfsCmd := fmt.Sprintf("mkfs.%s", fsType)
	log.Infof("formatting with command: %s %v", mkfsCmd, args)
	out, err := xfsExecFn(ctx, mkfsCmd, args...)
	if err != nil {
		log.WithFields(f).WithFields(log.Fields{log.FieldError: err.Error(), "out": string(out)}).Error(
			"format of disk failed")
		return nil, mkfsError(mkfsCmd, err, out)
	}
	log.WithFields(f).Info("disk successfully formatted")

	result := &XFSFormatResult{}
	switch {
	case v4Requested:
		result.Version, result.Warning = XFSFormatVersionV4, ErrXFSv4Deprecated
	case fsType == "xfs":
		result.Version, result.Warning = parseMkfsXFSVersion(out)
	}
	return result, nil
}
