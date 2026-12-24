#!/usr/bin/env bash
set -e
export PATH="$HOME/go-toolchain/go/bin:/usr/bin:/bin"
export GOTOOLCHAIN=local
export GOCACHE="$HOME/.cache/go-build"
export GOPROXY=off
cd /mnt/d/AI/gzt/freshness-hub
go run ./tools/mkico assets/icon-src.png assets/app.ico
ls -l assets/