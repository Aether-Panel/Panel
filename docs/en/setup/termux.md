# Host-only setup for Termux

Use the native Android Termux environment, not a generic Linux ARM64 executable. Use private Termux storage, because Android shared storage such as `/sdcard` does not supply the Unix permissions and executable files needed here. The example does not start Docker or expose the admin interface on the network.

## Build and configure

Build the frontend from the **same checkout** on a desktop using the project's Node and Yarn versions (`cd client && yarn install --frozen-lockfile --ignore-scripts && yarn build`). Before compiling Go, copy the resulting `client/frontend/dist` directory into the same path in the phone's checkout. Go embeds these assets, so Astro does not need to build on Android.

In Termux, install the build dependencies with `pkg install git golang clang make`. Check that `go version` meets the version in `go.mod`; otherwise use a supported newer Termux toolchain. SQLite uses CGO, so build the panel in Termux with its native Clang rather than installing a Linux/ARM64 binary or disabling CGO:

```sh
# From the panel checkout, inside Termux.
# client/frontend/dist must already contain the matching frontend build.
CGO_ENABLED=1 CC=clang go build -o "$HOME/skypanel" ./cmd/panel
mkdir -p "$HOME/.local/share/skypanel"
chmod 700 "$HOME/.local/share/skypanel"
cp -n config.termux.json "$HOME/.local/share/skypanel/config.json"
cd "$HOME/.local/share/skypanel"
"$HOME/skypanel" --config "$PWD/config.json" user add
"$HOME/skypanel" --config "$PWD/config.json" run
```

Create an administrator when adding the first user, then open `http://127.0.0.1:8080`. The SQLite database, logs, and server files are relative to the private working directory. Keep the same working directory when restarting. For autostart, use an installed Termux:Boot app with a script that changes to that directory and runs the same command; Android can still terminate background workloads.

Choose the **host** environment explicitly and use a trusted template that declares host support. Docker-only templates cannot be selected for direct host execution. `docker.enabled=false` disables Docker initialization and excludes Docker from new definitions; existing Docker definitions are logged and left unchanged, never converted to host processes. If moving back to Docker, remove that override and use the usual Docker configuration. Container-based panel updates are disabled in this mode; update by rebuilding the binary from a reviewed revision.

## Limits and safety

- The example explicitly disables the host `unshare` jail, which normal Android app processes usually cannot create. Only run trusted templates and game binaries: processes run under the Termux app UID and can read files that UID can access. Do not offer this setup as multi-user hosting.
- Android may restrict process and network readings in `/proc`. CPU and RSS can display zero when unavailable; console, disk usage and lifecycle reporting do not depend on those readings.
- Keep game ports above 1024. Choose Android-compatible game binaries and dependencies from Termux; a Linux x86-64 template is not a native Android package.
- The file server still checks for `openat2` at startup. If the device cannot provide it, this example deliberately does not silently weaken the file-access policy. Use a supported device rather than assuming every Android kernel is compatible.

A full Android/ARM64 lifecycle and the Android NDK cross-build are not CI-verified by this example. The Linux host checks exercise the same runtime but cannot establish Android background or kernel behavior.
