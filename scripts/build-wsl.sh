#!/usr/bin/env bash
set -e
export PATH="$HOME/go-toolchain/go/bin:$PATH"
export GOTOOLCHAIN=local
export GOMODCACHE=/mnt/c/Users/78505/go/pkg/mod
export GOSUMDB=off
export GOPROXY=off
export GOFLAGS=-mod=mod
export GOCACHE="$HOME/.cache/go-build"
cd /mnt/d/AI/gzt/freshness-hub
echo "== go version =="
go version
echo "== build linux =="
time go build -o dist/freshness-hub-linux-amd64 .
echo "== build windows =="
time GOOS=windows GOARCH=amd64 go build -ldflags "-H=windowsgui -s -w" -o dist/freshness-hub-windows-amd64.exe .
ls -lh dist/