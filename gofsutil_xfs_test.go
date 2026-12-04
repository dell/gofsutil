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
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXFSErrorStrings(t *testing.T) {
	assert.Equal(t, "XFS V4 format is not supported on this node (V5-only)", ErrXFSv4Unsupported.Error())
	assert.Equal(t, "XFS V4 support could not be determined on this node", ErrXFSCapabilityUnknown.Error())
	assert.Equal(t, "XFS V4 cannot be requested through mkfs format options; use xfsFormatVersion", ErrXFSv4FormatOptionRejected.Error())
	assert.Equal(t, "XFS V4 format is deprecated", ErrXFSv4Deprecated.Error())
}

func TestParseFormatOptions(t *testing.T) {
	tests := []struct {
		name           string
		opts           []string
		wantMount      []string
		wantFormatOpts []string
		wantVersion    string
	}{
		{
			name:      "no internal tokens",
			opts:      []string{"rw", "nouuid"},
			wantMount: []string{"rw", "nouuid"},
		},
		{
			name:           "tokens at first and last position",
			opts:           []string{"fsFormatOption:-L MyVolume", "rw", "xfsFormatVersion:v4"},
			wantMount:      []string{"rw"},
			wantFormatOpts: []string{"-L", "MyVolume"},
			wantVersion:    "v4",
		},
		{
			name:           "tokens in the middle",
			opts:           []string{"rw", "xfsFormatVersion:v5", "fsFormatOption:-b size=4096", "nouuid"},
			wantMount:      []string{"rw", "nouuid"},
			wantFormatOpts: []string{"-b", "size=4096"},
			wantVersion:    "v5",
		},
		{
			name:      "empty fsFormatOption adds no mkfs flags",
			opts:      []string{"defaults", "fsFormatOption:"},
			wantMount: []string{"defaults"},
		},
		{
			name:           "extra spaces are ignored",
			opts:           []string{"fsFormatOption:  -m   crc=1  "},
			wantFormatOpts: []string{"-m", "crc=1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseFormatOptions(tt.opts)
			assert.Equal(t, tt.wantMount, got.mountOpts)
			assert.Equal(t, tt.wantFormatOpts, got.fsFormatOption)
			assert.Equal(t, tt.wantVersion, got.xfsFormatVersion)
		})
	}
}

func TestStripInternalOptions(t *testing.T) {
	got := stripInternalOptions([]string{"xfsFormatVersion:v4", "ro", "fsFormatOption:-L MyVolume", "nouuid"})
	assert.Equal(t, []string{"ro", "nouuid"}, got)
	assert.Nil(t, stripInternalOptions(nil))
}

func TestValidateXFSFormatVersion(t *testing.T) {
	for _, valid := range []string{"", "v4", "v5"} {
		assert.NoError(t, validateXFSFormatVersion(valid), valid)
	}
	for _, invalid := range []string{"V4", "V5", "v3", "4"} {
		err := validateXFSFormatVersion(invalid)
		require.Error(t, err, invalid)
		assert.Contains(t, err.Error(), `"v4"`)
		assert.Contains(t, err.Error(), `"v5"`)
		assert.Contains(t, err.Error(), invalid)
	}
}

func TestCheckXFSFormatOption(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		v4Requested bool
		wantReject  bool
	}{
		{name: "-m crc=0", args: []string{"-m", "crc=0"}, wantReject: true},
		{name: "-mcrc=0", args: []string{"-mcrc=0"}, wantReject: true},
		{name: "-m finobt=0,crc=0", args: []string{"-m", "finobt=0,crc=0"}, wantReject: true},
		{name: "-m crc=0 with v4", args: []string{"-m", "crc=0"}, v4Requested: true, wantReject: true},
		{name: "-m crc = 0 with spaces in list", args: []string{"-m", "finobt=1, crc = 0"}, wantReject: true},
		{name: "-m crc=1 with v4", args: []string{"-m", "crc=1"}, v4Requested: true, wantReject: true},
		{name: "-m crc with v4", args: []string{"-m", "crc"}, v4Requested: true, wantReject: true},
		{name: "-m crc=1 without v4", args: []string{"-m", "crc=1"}},
		{name: "-m finobt=1 with v4", args: []string{"-m", "finobt=1"}, v4Requested: true},
		{name: "-b size=4096", args: []string{"-b", "size=4096"}},
		{name: "trailing -m without list", args: []string{"-b", "size=4096", "-m"}},
		{name: "-L label containing crc=0", args: []string{"-L", "crc=0"}},
		{name: "no args", args: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkXFSFormatOption(tt.args, tt.v4Requested)
			if tt.wantReject {
				assert.ErrorIs(t, err, ErrXFSv4FormatOptionRejected)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestParseXFSVersionnum(t *testing.T) {
	tests := []struct {
		name    string
		out     string
		want    string
		wantErr bool
	}{
		{
			name: "V5 with CRC",
			out:  "versionnum [0xb4b5+0x18a] = V5,NLINK,DIRV2,ALIGN,LOGV2,EXTFLG,MOREBITS,ATTR2,LAZYSBCOUNT,PROJID32BIT,CRC,FTYPE,FINOBT,SPARSE_INODES,REFLINK\n",
			want: "v5",
		},
		{
			name: "CRC token decides even without leading V5",
			out:  "versionnum [0xb4b5+0x18a] = NLINK,CRC,FTYPE\n",
			want: "v5",
		},
		{
			name: "leading V5 without CRC",
			out:  "versionnum [0xb4b5] = V5,NLINK\n",
			want: "v5",
		},
		{
			name: "V4 without CRC",
			out:  "versionnum [0xb4a4+0x8a] = V4,NLINK,DIRV2,ALIGN,LOGV2,EXTFLG,MOREBITS,ATTR2,LAZYSBCOUNT,PROJID32BIT,FTYPE\n",
			want: "v4",
		},
		{
			name:    "unknown leading token",
			out:     "versionnum [0x1] = V3,NLINK\n",
			wantErr: true,
		},
		{
			name:    "no versionnum line",
			out:     "xfs_db: /dev/sdc is not a valid XFS filesystem (unexpected SB magic number 0x00000000)\n",
			wantErr: true,
		},
		{
			name:    "versionnum line without =",
			out:     "versionnum [0x1]\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseXFSVersionnum(tt.out)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseMkfsXFSVersion(t *testing.T) {
	v5Out := []byte("meta-data=/dev/sda isize=512 agcount=4, agsize=65536 blks\n" +
		"         =                       sectsz=512   attr=2, projid32bit=1\n" +
		"         =                       crc=1        finobt=1, sparse=1, rmapbt=0\n")
	v4Out := []byte("         =                       crc=0        finobt=0, sparse=0, rmapbt=0\n")

	version, warning := parseMkfsXFSVersion(v5Out)
	assert.Equal(t, "v5", version)
	assert.NoError(t, warning)

	version, warning = parseMkfsXFSVersion(v4Out)
	assert.Equal(t, "v4", version)
	assert.ErrorIs(t, warning, ErrXFSv4Deprecated)

	version, warning = parseMkfsXFSVersion([]byte("unexpected output"))
	assert.Equal(t, "", version)
	assert.NoError(t, warning)

	version, warning = parseMkfsXFSVersion(nil)
	assert.Equal(t, "", version)
	assert.NoError(t, warning)
}

func TestBuildMkfsArgs(t *testing.T) {
	tests := []struct {
		name      string
		fsType    string
		formatOpt []string
		noDiscard bool
		want      []string
	}{
		{name: "ext4", fsType: "ext4", want: []string{"-F", "/dev/sda"}},
		{name: "ext3 nodiscard", fsType: "ext3", noDiscard: true, want: []string{"-F", "-E", "nodiscard", "/dev/sda"}},
		{name: "xfs", fsType: "xfs", want: []string{"/dev/sda"}},
		{name: "xfs nodiscard", fsType: "xfs", noDiscard: true, want: []string{"-K", "/dev/sda"}},
		{name: "xfs option", fsType: "xfs", formatOpt: []string{"-b", "size=4096"}, want: []string{"-b", "size=4096", "/dev/sda"}},
		{name: "xfs option nodiscard", fsType: "xfs", formatOpt: []string{"-b", "size=4096"}, noDiscard: true, want: []string{"-b", "size=4096", "-K", "/dev/sda"}},
		{name: "ext4 option nodiscard", fsType: "ext4", formatOpt: []string{"-L", "x"}, noDiscard: true, want: []string{"-L", "x", "-E", "nodiscard", "/dev/sda"}},
		{name: "ext4 option", fsType: "ext4", formatOpt: []string{"-L", "x"}, want: []string{"-L", "x", "/dev/sda"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, buildMkfsArgs(tt.fsType, "/dev/sda", tt.formatOpt, tt.noDiscard))
		})
	}
}

func TestBuildMkfsArgsDoesNotModifyInput(t *testing.T) {
	formatOpt := make([]string, 2, 10)
	copy(formatOpt, []string{"-b", "size=4096"})
	_ = buildMkfsArgs("xfs", "/dev/sda", formatOpt, true)
	assert.Equal(t, []string{"-b", "size=4096"}, formatOpt)
	assert.Equal(t, "", formatOpt[:cap(formatOpt)][2], "spare capacity of the caller's slice must not be written")
}

func TestMkfsError(t *testing.T) {
	cause := errors.New("exit status 1")
	err := mkfsError("mkfs.xfs", cause, []byte("  mkfs.xfs: /dev/sda appears to contain a filesystem\n"))
	assert.ErrorIs(t, err, cause)
	assert.Equal(t, "mkfs.xfs failed: exit status 1; output: mkfs.xfs: /dev/sda appears to contain a filesystem", err.Error())
}

// TestMkfsErrorMissingXFSBinary verifies that a missing mkfs.xfs binary is
// classified as ErrXFSCapabilityUnknown so the CSI driver returns
// FailedPrecondition.
func TestMkfsErrorMissingXFSBinary(t *testing.T) {
	cause := &exec.Error{Name: "mkfs.xfs", Err: exec.ErrNotFound}

	err := mkfsError("mkfs.xfs", cause, nil)

	require.ErrorIs(t, err, ErrXFSCapabilityUnknown)
	assert.Contains(t, err.Error(), "mkfs.xfs")
	assert.Contains(t, err.Error(), "not found")
}

// TestMkfsErrorMissingOtherBinaryNotClassified verifies that a missing binary
// for a non-XFS filesystem (e.g. mkfs.ext4) is NOT classified as
// ErrXFSCapabilityUnknown; it remains a plain format error.
func TestMkfsErrorMissingOtherBinaryNotClassified(t *testing.T) {
	cause := &exec.Error{Name: "mkfs.ext4", Err: exec.ErrNotFound}

	err := mkfsError("mkfs.ext4", cause, nil)

	assert.False(t, errors.Is(err, ErrXFSCapabilityUnknown))
	assert.Contains(t, err.Error(), "mkfs.ext4 failed")
}

func TestMockXFS(t *testing.T) {
	// Reset shared mock state so this test is independent of test order.
	GOFSMock.InduceGetXFSFormatVersionError = false
	GOFSMock.InduceDetectXFSCapabilityError = false
	GOFSMock.InduceFormatError = false
	GOFSMock.InduceBindMountError = false
	UseMockFS()
	defer func() {
		fs = &FS{ScanEntry: defaultEntryScanFunc}
		GOFSMock.InduceGetXFSFormatVersionError = false
		GOFSMock.InduceDetectXFSCapabilityError = false
		GOFSMock.InduceFormatError = false
		GOFSMock.InduceBindMountError = false
		GOFSMockXFSFormatVersion = ""
		GOFSMockXFSCapability = nil
		GOFSMockXFSFormatResult = nil
		GOFSMockMounts = nil
	}()
	ctx := context.Background()

	version, err := GetXFSFormatVersion(ctx, "/dev/sda")
	require.NoError(t, err)
	assert.Equal(t, "v5", version)
	GOFSMockXFSFormatVersion = "v4"
	version, err = GetXFSFormatVersion(ctx, "/dev/sda")
	require.NoError(t, err)
	assert.Equal(t, "v4", version)
	GOFSMock.InduceGetXFSFormatVersionError = true
	_, err = GetXFSFormatVersion(ctx, "/dev/sda")
	assert.Error(t, err)

	capability, err := DetectNodeXFSCapability(ctx)
	require.NoError(t, err)
	assert.Equal(t, &XFSCapability{SupportsV4: true, SupportsV5: true}, capability)
	GOFSMockXFSCapability = &XFSCapability{SupportsV5: true}
	capability, err = DetectNodeXFSCapability(ctx)
	require.NoError(t, err)
	assert.Equal(t, &XFSCapability{SupportsV5: true}, capability)
	GOFSMock.InduceDetectXFSCapabilityError = true
	_, err = DetectNodeXFSCapability(ctx)
	assert.ErrorIs(t, err, ErrXFSCapabilityUnknown)

	result, err := FormatWithResult(ctx, "/dev/sda", "/mnt/a", "xfs")
	require.NoError(t, err)
	assert.Equal(t, &XFSFormatResult{}, result)
	GOFSMockXFSFormatResult = &XFSFormatResult{Version: "v4", Warning: ErrXFSv4Deprecated}
	result, err = FormatWithResult(ctx, "/dev/sda", "/mnt/a", "xfs")
	require.NoError(t, err)
	assert.Equal(t, "v4", result.Version)
	assert.ErrorIs(t, result.Warning, ErrXFSv4Deprecated)
	GOFSMock.InduceFormatError = true
	_, err = FormatWithResult(ctx, "/dev/sda", "/mnt/a", "xfs")
	assert.Error(t, err)

	result, err = FormatAndMountWithResult(ctx, "/dev/sdb", "/mnt/b", "xfs")
	require.NoError(t, err)
	assert.Equal(t, "v4", result.Version)
	GOFSMock.InduceBindMountError = true
	_, err = FormatAndMountWithResult(ctx, "/dev/sdb", "/mnt/b", "xfs")
	assert.Error(t, err)
}
