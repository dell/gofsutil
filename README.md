:lock: **Important Notice**

Starting with **Container Storage Module (CSM) 1.19**, the official GitHub repository is the [container-storage-modules](https://github.com/dell/container-storage-modules). The existing standalone GitHub repositories will be deprecated beginning with **CSM 1.21**.

| Current repo location | Monorepo location |
|----------------------|-------------------|
| [gofsutil](https://github.com/dell/gofsutil) | `src/gofsutil` |

<!--
Copyright (c) 2022-2025 Dell Inc., or its subsidiaries. All Rights Reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
-->

# Mount
A portable Go library for filesystem related operations such as mount,
format, etc.

## XFS V4/V5

New XFS file systems are created in the newest format the node supports (V5 on
current systems). The following APIs support drivers that must handle XFS V4:

| API | Description |
|-----|-------------|
| `GetXFSFormatVersion(ctx, device)` | Returns `"v4"` or `"v5"` for an XFS device by reading its superblock with `xfs_db -r -c version`. Call it on an unmounted device. |
| `DetectNodeXFSCapability(ctx)` | Reports whether the node kernel can mount V4 and V5, using a scratch loop-mount probe. Successful results are cached for the process lifetime. |
| `FormatWithResult(...)` / `FormatAndMountWithResult(...)` | Same as `Format` / `FormatAndMount`, and also return an `XFSFormatResult` with the version created and a non-blocking `Warning`. `Format` / `FormatAndMount` are unchanged and discard the result. |

Options passed to the format functions may contain two internal tokens, at any
position. They are never passed to `mount(8)`:

- `fsFormatOption:<mkfs flags>` adds `mkfs` flags.
- `xfsFormatVersion:v4` or `xfsFormatVersion:v5` requests an XFS version.
  V5 is the default; `v4` is the only way to request V4 and is honoured only
  when the node kernel can mount V4.

Errors:

| Error | When |
|-------|------|
| `ErrXFSv4Unsupported` | V4 requested, the node kernel cannot mount V4 |
| `ErrXFSCapabilityUnknown` | V4 requested, kernel support could not be determined |
| `ErrXFSv4FormatOptionRejected` | `fsFormatOption` contains `-m crc=0`, or a `crc` suboption together with `xfsFormatVersion:v4` |
| `ErrXFSv4Deprecated` | Never returned as an error; set as `XFSFormatResult.Warning` when V4 was created |

A failed `mkfs` is returned by both `Format` and `FormatAndMount` as
`mkfs.<type> failed: <error>; output: <mkfs output>`, wrapping the original
error.

