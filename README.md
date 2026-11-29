# Document Converter

English | [简体中文](README.zh-CN.md)

A lightweight Go HTTP service for Office/Markdown-to-PDF and DOC-to-DOCX conversion using LibreOffice in headless mode. Listens on port `5000`.

## Features

- Convert Word documents (`.doc`, `.docx`, `.odt`, `.rtf`) to PDF
- Convert Excel spreadsheets (`.xls`, `.xlsx`, `.ods`, `.csv`) to PDF
- Convert PowerPoint presentations (`.ppt`, `.pptx`, `.odp`) to PDF
- Convert Markdown files (`.md`, case-insensitive) to PDF
- Convert `.doc` to `.docx` (HTML is not supported)
- Mount custom fonts and inspect available fonts and font matching
- Isolated temporary directories and LibreOffice profiles per conversion
- Bounded concurrency, uploads, conversion time and command-output buffers
- Task cleanup when each request finishes, plus hourly cleanup of abandoned temporary files older than one hour

## Requirements

- Go 1.23 or later for local development
- LibreOffice available as `soffice`; Markdown-to-PDF requires version 26.2 or later
- Fontconfig (`fc-cache`, `fc-list`, `fc-match`) for font loading and diagnostics

The Docker image includes LibreOffice, Fontconfig and the fonts in this repository. Linux supports request-scoped process-group termination, preserving the group leader's PID until cleanup is complete; other platforms only terminate the directly started process. Manually launched or daemonized processes that leave the task's process group are not covered by that group cleanup.

## API

### `POST /convert/to-pdf`

Upload an Office document or Markdown file in the multipart `file` field. The request must use `Content-Type: multipart/form-data` with a boundary; curl sets this automatically when using `-F`.

| Format | Extensions |
|--------|------------|
| Word | `.doc` `.docx` `.odt` `.rtf` |
| Excel | `.xls` `.xlsx` `.ods` `.csv` |
| PowerPoint | `.ppt` `.pptx` `.odp` |
| Markdown | `.md` (case-insensitive) |

```bash
curl -X POST -F "file=@example.docx" http://localhost:5000/convert/to-pdf -o output.pdf
curl -X POST -F "file=@example.xlsx" http://localhost:5000/convert/to-pdf -o output.pdf
curl -X POST -F "file=@example.pptx" http://localhost:5000/convert/to-pdf -o output.pdf
curl --fail-with-body -F "file=@example.md" http://localhost:5000/convert/to-pdf -o output.pdf
```

LibreOffice detects Markdown automatically and exports PDF directly through Writer, without an HTML or DOCX intermediate. LibreOffice 26.2+ is required; the image does not pin its LibreOffice version, so check `soffice --version` inside the container rather than relying on the `latest` tag.

A sample tested on LibreOffice 26.2.7.3 converted Chinese/English text, headings, bold/italic text, lists, blockquotes, fenced code blocks and a simple table. Layout checks used extracted PDF text, styles and coordinates, not a full page-by-page visual review. Images, complex tables, Mermaid, math formulas and embedded HTML remain unverified; compatibility with all Markdown dialects is not guaranteed. The API processes a single uploaded file and does not accept accompanying images or resource files.

**Success**: PDF file (`application/pdf`), attachment filename `output.pdf`. The multipart field remains `file`; no request parameters were added to existing conversion endpoints.

### `POST /convert/to-docx`

Upload a `.doc` file in the multipart `file` field.

```bash
curl -X POST -F "file=@example.doc" http://localhost:5000/convert/to-docx -o output.docx
```

**Success**: DOCX file (`application/vnd.openxmlformats-officedocument.wordprocessingml.document`), attachment filename `output.docx`.

### `GET /fonts`

List installed font families and styles, deduplicated and sorted. Font file paths are not exposed. Each font reports the first family/style name advertised by Fontconfig, not every localized alias. The count is the number of unique family/style pairs, not the number of font files.

```bash
curl http://localhost:5000/fonts
```

```json
{
  "count": 2,
  "fonts": [
    {"family": "Sarabun", "style": "Bold"},
    {"family": "Sarabun", "style": "Regular"}
  ]
}
```

### `GET /fonts/match?name=...`

Return the font that Fontconfig would select for a family name. The `name` is a literal family, not a Fontconfig expression; it must be non-empty, valid UTF-8, at most 256 bytes, and contain no control characters.

```bash
curl -G --data-urlencode "name=Microsoft YaHei" http://localhost:5000/fonts/match
```

Example when Fontconfig selects a substitute:

```json
{
  "requested": "Microsoft YaHei",
  "matched": {"family": "Noto Sans CJK SC", "style": "Regular"}
}
```

A successful match **does not mean the requested font is installed**, that all document characters are covered, or that LibreOffice will reproduce the original layout exactly. The result is Fontconfig's family-level match; LibreOffice can also apply document-specific and glyph fallback rules.

Font queries have a separate concurrency limit of one, a five-second command timeout and a 4 MiB output limit. They do not occupy conversion slots. Oversized output returns an error rather than a partial font list.

### `GET /`

Health check. Returns `OK`; it does not run a conversion or verify LibreOffice readiness.

### Errors

Errors remain plain text rather than introducing a new JSON error schema.

| Status | Meaning |
|--------|---------|
| `400` | Invalid upload, unsupported format or invalid font name |
| `405` | Wrong HTTP method |
| `408` | Upload read timed out (when the connection still permits a response) |
| `413` | Multipart request body exceeds `MAX_UPLOAD_SIZE_MB` |
| `503` | Conversion/font-query capacity reached, or a Fontconfig tool is unavailable |
| `504` | Conversion or font command timed out |
| `500` | Conversion/output/font-query failure |

There is no conversion queue. A busy request is rejected before upload parsing; early upload errors close the HTTP/1.x connection to avoid waiting for an unread upload before sending the error. Callers should retry with a bounded backoff rather than sending unlimited simultaneous retries. When downloading with curl, inspect the HTTP status so an error response is not mistaken for a document. These endpoints have no built-in authentication; expose them only to trusted callers, or put authentication and network access controls in front of the service.

## Configuration

| Environment variable | Default | Meaning |
|----------------------|---------|---------|
| `MAX_CONCURRENT_CONVERSIONS` | `1` | Maximum simultaneous conversions across both endpoints, including upload, response transfer and cleanup |
| `CONVERSION_TIMEOUT` | `120s` | LibreOffice command timeout; Go duration syntax such as `30s` or `3m` |
| `MAX_UPLOAD_SIZE_MB` | `50` | Entire multipart request-body limit in MiB (1 MiB = 1,048,576 bytes), including multipart overhead |

Values must be positive. Invalid configuration prevents startup. The default body limit is not a promise that a file of exactly 50 MiB fits after multipart overhead.

Request headers have a five-second read timeout, the whole upload has a 120-second read timeout, and idle connections expire after 60 seconds. The total write deadline covers the 120-second upload window, the configured conversion timeout and a 60-second response window. Large uploads/downloads must fit within these limits; configure a reverse proxy's body-size and timeout limits consistently.

Multipart file data keeps at most 1 MiB in memory before spilling to the Go process's OS temporary directory; the service explicitly removes these multipart files when the request finishes. Non-file form fields have Go's separate multipart parser limits. LibreOffice receives a private profile and task-local temporary directory. Task cleanup runs after success, failure, cancellation or timeout; failed deletions are logged and left for the stale-file sweep, which skips active task directories. Use a private temporary volume per service instance rather than sharing one between replicas.

These protections reduce concurrency peaks and terminate stalled work under normal OS process semantics; **they are not a per-process memory ceiling**. A single complex document can still consume substantial memory. The command timeout initiates termination, but cannot guarantee immediate exit if the kernel cannot complete a kill (for example, uninterruptible I/O); cleanup and release of the conversion slot wait for the direct child to exit. This service does not enforce a total disk quota or isolate network/file access by LibreOffice; body-size limits are not a substitute for running it in a suitably restricted container.

## Docker

### docker run

```bash
docker run -d \
  --name document-converter \
  --init \
  --restart unless-stopped \
  -p 5000:5000 \
  -v "$(pwd)/fonts:/app/fonts:ro" \
  -v "$(pwd)/tmp:/app/tmp" \
  -e LANG=zh_CN.UTF-8 \
  -e LC_ALL=zh_CN.UTF-8 \
  -e MAX_CONCURRENT_CONVERSIONS=1 \
  -e CONVERSION_TIMEOUT=120s \
  -e MAX_UPLOAD_SIZE_MB=50 \
  zzy1998/document-converter:latest
```

`--init` provides a container init process to reap orphaned child processes. It complements conversion process-group cleanup; it does not impose a memory limit or fix all out-of-memory failures.

### Fonts

把 `.ttf`、`.otf`、`.ttc` 文件放到宿主机 `fonts` 目录，挂载到 `/app/fonts`。容器启动时自动刷新字体缓存；添加字体后重启容器即可。字体按文件内部的 family 名称识别，仅修改文件名不会改变字体名称。

```bash
docker exec document-converter fc-match "Microsoft YaHei"
docker exec document-converter fc-list :lang=zh family style
```

There is no application-level font-name rewriting. Missing fonts are substituted by LibreOffice/Fontconfig, which can change layout or leave missing glyphs. Install/mount the original fonts when fidelity matters, subject to their licenses. The font endpoints inspect the current font cache and do not install fonts or refresh that cache.

### Docker Compose

```yaml
services:
  document-converter:
    image: zzy1998/document-converter:latest
    ports:
      - "5000:5000"
    restart: unless-stopped
    init: true
    environment:
      - LANG=zh_CN.UTF-8
      - LC_ALL=zh_CN.UTF-8
      - MAX_CONCURRENT_CONVERSIONS=1
      - CONVERSION_TIMEOUT=120s
      - MAX_UPLOAD_SIZE_MB=50
    volumes:
      - ./fonts:/app/fonts:ro
      - ./tmp:/app/tmp
```

### Optional memory limit

No memory hard limit is preset. Choose a limit based on host capacity, other services, and representative documents. For example, add `--memory=2g` to `docker run`, or `mem_limit: 2g` to the Compose service. **2 GiB is an example, not a recommended value for every host.** Docker swap policy is separate; review `--memory-swap`/`memswap_limit` for the target host if swap must also be bounded.

Hitting the limit can terminate LibreOffice or the container and lose the current conversion. `unless-stopped` restarts a container when its main process exits; it does not restart the container just because a child process dies or a live service hangs. Configuration examples do not change containers that are already running. Recreate the container with the new image and options to apply this release; restarting an old container alone does not load the new binary or add `--init`.

### Investigating long-running memory problems

如果再次出现整机卡顿或疑似 OOM，尽量先保存现场。现有证据不足以断定是本服务泄漏，重启后恢复也不能证明根因。

Run on the Linux Docker host (kernel logs may require root privileges):

```bash
docker stats --no-stream document-converter
docker inspect --format '{{json .State}}' document-converter
docker inspect --format 'Memory={{.HostConfig.Memory}} MemorySwap={{.HostConfig.MemorySwap}} RestartCount={{.RestartCount}}' document-converter
docker top document-converter -eo pid,ppid,rss,args
docker logs --since 1h --tail 200 document-converter
free -h
journalctl -k --since "2 hours ago"
```

Look for kernel `Out of memory`/`Killed process` records and record the killed PID/process, container state, memory usage and process counts before restarting. Container `OOMKilled` alone does not prove or exclude a child-process OOM. Collect trends over time to distinguish Go growth, LibreOffice growth, concurrency peaks and host-wide pressure. Process arguments/logs may contain paths; redact sensitive details before sharing them.

## Local development

```bash
go build -o document-converter .
./document-converter
```

Tests use the Go test executable as a fake external converter, so unit tests do not require LibreOffice. Linux-only process-group tests must run on Linux. These tests cover resource-control behavior, not document rendering quality; verify representative documents against the fonts and LibreOffice version in your deployment.

```bash
go test ./...
```

## License

MIT License. See `LICENSE` for details.
