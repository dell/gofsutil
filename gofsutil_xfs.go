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
	"os/exec"
	"regexp"
	"strings"
)

const (
	// XFSFormatVersionV4 requests (or reports) the deprecated XFS V4 on-disk format.
	XFSFormatVersionV4 = "v4"
	// XFSFormatVersionV5 requests (or reports) the XFS V5 on-disk format, the default.
	XFSFormatVersionV5 = "v5"

	// FSFormatOptionPrefix prefixes an option-list entry carrying extra mkfs flags.
	// It is an internal gofsutil control token and is never passed to mount(8).
	FSFormatOptionPrefix = "fsFormatOption:"
	// XFSFormatVersionPrefix prefixes an option-list entry requesting an XFS format
	// version ("v4" or "v5"). It is an internal gofsutil control token and is never
	// passed to mount(8).
	XFSFormatVersionPrefix = "xfsFormatVersion:"
)

var (
	// ErrXFSv4Unsupported is returned when XFS V4 is requested on a node whose
	// kernel cannot mount V4.
	ErrXFSv4Unsupported = errors.New("XFS V4 format is not supported on this node (V5-only)")

	// ErrXFSCapabilityUnknown is returned when the node kernel's XFS V4 support
	// could not be determined. No V4 volume is created in that case.
	ErrXFSCapabilityUnknown = errors.New("XFS V4 support could not be determined on this node")

	// ErrXFSv4FormatOptionRejected is returned when mkfs format options try to
	// request V4 (crc=0), or conflict with an explicit V4 request.
	ErrXFSv4FormatOptionRejected = errors.New("XFS V4 cannot be requested through mkfs format options; use xfsFormatVersion")

	// ErrXFSv4Deprecated is delivered only as XFSFormatResult.Warning when an XFS
	// V4 file system was created. It is never returned as an operation error.
	ErrXFSv4Deprecated = errors.New("XFS V4 format is deprecated")
)

// XFSCapability reports which XFS on-disk formats the node kernel can mount.
type XFSCapability struct {
	// SupportsV4 is true when the kernel mounted a freshly created V4 image.
	SupportsV4 bool
	// SupportsV5 is true when the kernel mounted a V4 or V5 image.
	SupportsV5 bool
}

// XFSFormatResult describes the outcome of a successful format operation.
type XFSFormatResult struct {
	// Version is "v4" or "v5" for XFS when known, otherwise "".
	Version string
	// Warning is ErrXFSv4Deprecated when an XFS V4 file system was created,
	// otherwise nil. It never indicates a failed operation.
	Warning error
}

// formatOptions is the result of separating internal gofsutil control tokens
// from the mount options passed to format and formatAndMount.
type formatOptions struct {
	mountOpts        []string
	fsFormatOption   []string
	xfsFormatVersion string
}

// parseFormatOptions scans every element of opts for the internal
// fsFormatOption: and xfsFormatVersion: tokens and returns them separately from
// the remaining mount options.
func parseFormatOptions(opts []string) formatOptions {
	var parsed formatOptions
	for _, opt := range opts {
		switch {
		case strings.HasPrefix(opt, FSFormatOptionPrefix):
			parsed.fsFormatOption = append(parsed.fsFormatOption,
				strings.Fields(strings.TrimPrefix(opt, FSFormatOptionPrefix))...)
		case strings.HasPrefix(opt, XFSFormatVersionPrefix):
			parsed.xfsFormatVersion = strings.TrimPrefix(opt, XFSFormatVersionPrefix)
		default:
			parsed.mountOpts = append(parsed.mountOpts, opt)
		}
	}
	return parsed
}

// stripInternalOptions removes the internal fsFormatOption: and
// xfsFormatVersion: tokens so they never reach mount(8).
func stripInternalOptions(opts []string) []string {
	return parseFormatOptions(opts).mountOpts
}

// validateXFSFormatVersion accepts "v4", "v5" or an empty (absent) value.
func validateXFSFormatVersion(version string) error {
	switch version {
	case "", XFSFormatVersionV4, XFSFormatVersionV5:
		return nil
	}
	return fmt.Errorf("invalid xfsFormatVersion %q: valid values are %q, %q or empty",
		version, XFSFormatVersionV4, XFSFormatVersionV5)
}

// checkXFSFormatOption rejects mkfs.xfs flags that request XFS V4 through
// "-m crc=0" (in the "-m <list>" or "-m<list>" form), and any crc suboption
// when V4 was requested explicitly through xfsFormatVersion.
func checkXFSFormatOption(mkfsArgs []string, v4Requested bool) error {
	for i := 0; i < len(mkfsArgs); i++ {
		var list string
		switch arg := mkfsArgs[i]; {
		case arg == "-m":
			if i+1 >= len(mkfsArgs) {
				continue
			}
			i++
			list = mkfsArgs[i]
		case strings.HasPrefix(arg, "-m"):
			list = strings.TrimPrefix(arg, "-m")
		default:
			continue
		}
		for _, sub := range strings.Split(list, ",") {
			name, value, _ := strings.Cut(strings.TrimSpace(sub), "=")
			if strings.TrimSpace(name) != "crc" {
				continue
			}
			if v4Requested || strings.TrimSpace(value) == "0" {
				return fmt.Errorf("%w: '-m %s'", ErrXFSv4FormatOptionRejected, list)
			}
		}
	}
	return nil
}

// parseXFSVersionnum parses the "versionnum" line printed by
// "xfs_db -r -c version" and returns "v4" or "v5". Feature tokens are parsed,
// not the hexadecimal values.
func parseXFSVersionnum(out string) (string, error) {
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "versionnum") {
			continue
		}
		_, features, found := strings.Cut(line, "=")
		if !found {
			break
		}
		tokens := strings.Split(features, ",")
		for i := range tokens {
			tokens[i] = strings.TrimSpace(tokens[i])
		}
		for _, token := range tokens {
			if token == "CRC" {
				return XFSFormatVersionV5, nil
			}
		}
		switch tokens[0] {
		case "V5":
			return XFSFormatVersionV5, nil
		case "V4":
			return XFSFormatVersionV4, nil
		}
		return "", fmt.Errorf("unrecognized XFS versionnum %q", strings.TrimSpace(features))
	}
	return "", errors.New("no XFS versionnum found in xfs_db output")
}

var mkfsXFSCRCRegex = regexp.MustCompile(`\bcrc=([01])\b`)

// parseMkfsXFSVersion reads the crc= value from mkfs.xfs output that was already
// captured. Unparseable output yields an unknown version and no warning.
func parseMkfsXFSVersion(out []byte) (string, error) {
	match := mkfsXFSCRCRegex.FindSubmatch(out)
	if match == nil {
		return "", nil
	}
	if string(match[1]) == "0" {
		return XFSFormatVersionV4, ErrXFSv4Deprecated
	}
	return XFSFormatVersionV5, nil
}

// buildMkfsArgs builds the mkfs arguments for the given file system type,
// optional user format options and the NoDiscard setting.
func buildMkfsArgs(fsType, source string, fsFormatOption []string, noDiscard bool) []string {
	isExt := fsType == "ext4" || fsType == "ext3"
	// if no fs format option is provided
	if len(fsFormatOption) == 0 {
		switch {
		case isExt && noDiscard:
			// -E nodiscard option to improve mkfs times
			return []string{"-F", "-E", "nodiscard", source}
		case isExt:
			return []string{"-F", source}
		case fsType == "xfs" && noDiscard:
			// -K option (nodiscard) to improve mkfs times
			return []string{"-K", source}
		}
		return []string{source}
	}
	// user provides format option
	args := append([]string{}, fsFormatOption...)
	switch {
	case noDiscard && isExt:
		// -E nodiscard option to improve mkfs times
		args = append(args, "-E", "nodiscard")
	case noDiscard && fsType == "xfs":
		// -K option (nodiscard) to improve mkfs times
		args = append(args, "-K")
	}
	return append(args, source)
}

// mkfsError names the mkfs binary, includes its output and wraps the original error.
// A missing mkfs.xfs binary is classified as ErrXFSCapabilityUnknown so that the
// CSI driver can return FailedPrecondition.
func mkfsError(mkfsCmd string, err error, out []byte) error {
	if mkfsCmd == "mkfs.xfs" && errors.Is(err, exec.ErrNotFound) {
		return fmt.Errorf("%w: %s not found: %w", ErrXFSCapabilityUnknown, mkfsCmd, err)
	}
	return fmt.Errorf("%s failed: %w; output: %s", mkfsCmd, err, strings.TrimSpace(string(out)))
}

// GetXFSFormatVersion returns "v4" or "v5" for an XFS-formatted device by
// reading its superblock with "xfs_db -r -c version". The device should not be
// mounted.
func GetXFSFormatVersion(ctx context.Context, device string) (string, error) {
	return fs.GetXFSFormatVersion(ctx, device)
}

// DetectNodeXFSCapability reports whether the node kernel can mount XFS V4 and
// V5, using a scratch loop-mount probe. A successful result is cached for the
// lifetime of the process; ErrXFSCapabilityUnknown is not cached.
func DetectNodeXFSCapability(ctx context.Context) (*XFSCapability, error) {
	return fs.DetectNodeXFSCapability(ctx)
}

// FormatWithResult formats the given disk like Format and reports the XFS
// format version created. The "xfsFormatVersion:v4" option requests XFS V4,
// which is refused with ErrXFSv4Unsupported or ErrXFSCapabilityUnknown when the
// node kernel cannot mount V4. A created V4 file system is reported through
// XFSFormatResult.Warning (ErrXFSv4Deprecated) with a nil error.
func FormatWithResult(
	ctx context.Context,
	source, target, fsType string,
	opts ...string,
) (*XFSFormatResult, error) {
	return fs.FormatWithResult(ctx, source, target, fsType, opts...)
}

// FormatAndMountWithResult formats (if unformatted) and mounts the given disk
// like FormatAndMount and reports the XFS format version created, with the
// same xfsFormatVersion handling as FormatWithResult.
func FormatAndMountWithResult(
	ctx context.Context,
	source, target, fsType string,
	opts ...string,
) (*XFSFormatResult, error) {
	return fs.FormatAndMountWithResult(ctx, source, target, fsType, opts...)
}

// GetXFSFormatVersion returns "v4" or "v5" for an XFS-formatted device.
func (fs *FS) GetXFSFormatVersion(ctx context.Context, device string) (string, error) {
	return fs.getXFSFormatVersion(ctx, device)
}

// DetectNodeXFSCapability reports whether the node kernel can mount XFS V4 and V5.
func (fs *FS) DetectNodeXFSCapability(ctx context.Context) (*XFSCapability, error) {
	return fs.detectNodeXFSCapability(ctx)
}

// FormatWithResult formats the given disk and reports the XFS format version created.
func (fs *FS) FormatWithResult(
	ctx context.Context,
	source, target, fsType string,
	options ...string,
) (*XFSFormatResult, error) {
	return fs.formatWithResult(ctx, source, target, fsType, options...)
}

// FormatAndMountWithResult formats (if needed) and mounts the given disk and
// reports the XFS format version created.
func (fs *FS) FormatAndMountWithResult(
	ctx context.Context,
	source, target, fsType string,
	options ...string,
) (*XFSFormatResult, error) {
	return fs.formatAndMountWithResult(ctx, source, target, fsType, options...)
}
