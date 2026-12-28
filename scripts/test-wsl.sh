#!/usr/bin/env bash
set -e
export PATH="$HOME/go-toolchain/go/bin:/usr/bin:/bin"
export GOTOOLCHAIN=local
export GOMODCACHE=/mnt/c/Users/78505/go/pkg/mod
export GOSUMDB=off
export GOPROXY=off
export GOFLAGS=-mod=mod
export GOCACHE="$HOME/.cache/go-build"
cd /mnt/d/AI/gzt/freshness-hub
go vet ./...
go test -count=1 -v -run 'TestAlert|TestWeCom|TestBuildAlert|TestGroup' .