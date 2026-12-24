#!/usr/bin/env bash
set -e
export PATH="$HOME/go-toolchain/go/bin:/usr/bin:/bin"
export GOTOOLCHAIN=local
export GOCACHE="$HOME/.cache/go-build"
export GOPROXY=off
rm -rf "$HOME/rsrc-src"
cp -r /mnt/c/Users/78505/go/pkg/mod/github.com/akavel/rsrc@v0.10.2 "$HOME/rsrc-src"
chmod -R u+w "$HOME/rsrc-src"
cd "$HOME/rsrc-src"
go build -o "$HOME/rsrc" .
cd /mnt/d/AI/gzt/freshness-hub
"$HOME/rsrc" -ico assets/app.ico -o rsrc_windows_amd64.syso
ls -l rsrc_windows_amd64.syso