# Hopscotch

A single-binary, self-hosted drop-off spot for your home LAN. Drop files or folders from any device on your network and download them later from any other device — no accounts, no folders, no external CDNs.

## Features

- **Single page:** Large drag-and-drop zone above a flat, live-updating list (SSE).
- **Parallel & resumable uploads:** Streams files straight to disk in 32 MB chunks with per-file progress bars, automatic retry on hiccups, and folder flattening.
- **Full LAN speed:** Handles 50 GB+ files on 256 MB RAM; downloads use zero-copy streaming with HTTP Range resume support.
- **Auto-expiry:** Files are deleted automatically after `RETENTION` (default 24h), with a per-upload dropdown (`1 hour` / `1 day` / `1 week`).
- **Safe defaults:** Random on-disk IDs, sanitized filenames, safe `Content-Disposition`, automatic `" (2)"` collision handling, optional shared `PIN`.

## Build (`linux/amd64`)

Requires Go 1.21+:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o hopscotch .
