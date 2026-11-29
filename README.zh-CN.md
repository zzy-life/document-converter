# Document Converter（文档转换服务）

[English](README.md) | 简体中文

使用 Go 编写的轻量级 HTTP 服务，通过 LibreOffice 无界面模式将 Office 文档或 Markdown 文件转换为 PDF，或将 DOC 转换为 DOCX。默认监听 `5000` 端口。

## 功能

- Word 文档（`.doc`、`.docx`、`.odt`、`.rtf`）转 PDF
- Excel 表格（`.xls`、`.xlsx`、`.ods`、`.csv`）转 PDF
- PowerPoint 演示文稿（`.ppt`、`.pptx`、`.odp`）转 PDF
- Markdown 文件（`.md`，不区分大小写）转 PDF
- `.doc` 转 `.docx`，**不支持 HTML**
- 支持挂载自定义字体，查询可用字体及字体匹配结果
- 每次转换使用独立临时目录和 LibreOffice 用户配置目录（profile）
- 限制转换并发数、上传大小、转换时长及命令输出缓存
- 请求结束时清理任务文件，并每小时清理超过一小时的遗留临时文件

## 环境要求

- 本地开发需要 Go 1.23 或更高版本
- LibreOffice，可通过 `soffice` 命令调用；Markdown 转 PDF 需要 26.2 或更高版本
- Fontconfig，使用 `fc-cache`、`fc-list`、`fc-match` 加载和诊断字体

Docker 镜像已包含 LibreOffice、Fontconfig 和本仓库中的字体。Linux 支持按请求终止进程组，在清理完成前保留进程组首进程的 PID；其他平台仅终止直接启动的进程。主动脱离任务进程组的进程不在该进程组清理范围内。

下文命令采用 Bash 语法，Windows 用户可在 Git Bash 或 WSL 中执行。若在 Windows PowerShell 中调用 curl，请使用 `curl.exe`，避免与 `Invoke-WebRequest` 别名混淆；多行 Bash 命令不能直接照搬到 PowerShell。

## API 接口

### `POST /convert/to-pdf`

通过 multipart 表单的 `file` 字段上传 Office 文档或 Markdown 文件。请求必须使用带有 boundary 的 `Content-Type: multipart/form-data`；使用 curl 的 `-F` 参数时会自动设置，不需要手动填写请求头。

| 文档类型 | 支持的扩展名 |
|----------|--------------|
| Word | `.doc` `.docx` `.odt` `.rtf` |
| Excel | `.xls` `.xlsx` `.ods` `.csv` |
| PowerPoint | `.ppt` `.pptx` `.odp` |
| Markdown | `.md`（不区分大小写） |

```bash
curl -X POST -F "file=@example.docx" http://localhost:5000/convert/to-pdf -o output.pdf
curl -X POST -F "file=@example.xlsx" http://localhost:5000/convert/to-pdf -o output.pdf
curl -X POST -F "file=@example.pptx" http://localhost:5000/convert/to-pdf -o output.pdf
curl --fail-with-body -F "file=@example.md" http://localhost:5000/convert/to-pdf -o output.pdf
```

Markdown 由 LibreOffice 自动识别并通过 Writer 直接导出 PDF，无需先转换为 HTML 或 DOCX。需要 LibreOffice 26.2+；镜像未锁定 LibreOffice 版本，可在容器内执行 `soffice --version` 确认，不能仅根据 `latest` 标签判断。

已在 LibreOffice 26.2.7.3 上用样例验证：中英文文本、标题、加粗/斜体、列表、引用、围栏代码块及简单表格可转换。排版检查依据 PDF 提取的文本、样式和坐标，未完成逐页目视验收；图片、复杂表格、Mermaid、数学公式、内嵌 HTML 等能力未验证，不保证所有 Markdown 方言兼容。接口只处理单个上传文件，不提供配套图片或资源文件上传。

**成功响应**：PDF 文件，类型为 `application/pdf`，下载文件名为 `output.pdf`。上传字段仍为 `file`，现有转换接口没有新增请求参数。

### `POST /convert/to-docx`

通过 multipart 表单的 `file` 字段上传 `.doc` 文件。

```bash
curl -X POST -F "file=@example.doc" http://localhost:5000/convert/to-docx -o output.docx
```

**成功响应**：DOCX 文件，类型为 `application/vnd.openxmlformats-officedocument.wordprocessingml.document`，下载文件名为 `output.docx`。

### `GET /fonts`

查询已安装字体的字体族和样式，返回结果经过去重和排序，不暴露字体文件路径。每项只返回 Fontconfig 提供的第一个字体族名称和样式名称，不列出所有本地化别名。`count` 表示去重后的“字体族 + 样式”组合数量，不是字体文件数量。

```bash
curl http://localhost:5000/fonts
```

响应示例：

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

查询 Fontconfig 会为指定字体族选择的实际字体。`name` 是普通字体族名称，不是 Fontconfig 表达式；必须为非空的有效 UTF-8 字符串，最多 256 字节，不能包含控制字符。

```bash
curl -G --data-urlencode "name=Microsoft YaHei" http://localhost:5000/fonts/match
```

Fontconfig 选择替代字体时的响应示例：

```json
{
  "requested": "Microsoft YaHei",
  "matched": {"family": "Noto Sans CJK SC", "style": "Regular"}
}
```

**匹配成功不代表请求的原字体已安装**，也不保证覆盖文档中的所有字符或完全还原原有排版。此接口展示的是 Fontconfig 在字体族层面的匹配结果，LibreOffice 还可能根据文档设置和具体字符使用其他替代规则。

字体查询使用独立的并发限制：最多同时执行 1 次，命令超时 5 秒，输出上限 4 MiB，不占用文档转换名额。输出超过限制时返回错误，不返回不完整的字体列表。

### `GET /`

健康检查，返回 `OK`。此接口不会执行实际转换，也不检查 LibreOffice 是否已就绪。

### 错误响应

错误仍返回纯文本，不引入新的 JSON 错误结构。

| HTTP 状态码 | 含义 |
|-------------|------|
| `400` | 上传请求无效、格式不受支持或字体名称无效 |
| `405` | HTTP 请求方法不正确 |
| `408` | 上传读取超时，仅在连接仍允许发送响应时返回 |
| `413` | multipart 请求体超过 `MAX_UPLOAD_SIZE_MB` 限制 |
| `503` | 转换或字体查询并发已满，或 Fontconfig 工具不可用 |
| `504` | 文档转换或字体查询命令超时 |
| `500` | 转换、输出文件读取或字体查询失败 |

服务不提供转换等待队列。并发已满时，在解析上传前拒绝请求；提前拒绝上传时关闭 HTTP/1.x 连接，避免为了发送错误响应而等待尚未读取的上传内容。调用方应采用有上限、带退避间隔的重试，不要无限并发重试。

使用 curl 下载时，请检查 HTTP 状态码，避免把错误文本误当作文档保存。接口没有内置身份认证，应仅向可信调用方开放，或在服务前配置身份认证与网络访问控制。

## 配置

| 环境变量 | 默认值 | 说明 |
|----------|--------|------|
| `MAX_CONCURRENT_CONVERSIONS` | `1` | 两个转换接口共用的最大并发数，覆盖上传、转换、响应传输和清理阶段 |
| `CONVERSION_TIMEOUT` | `120s` | LibreOffice 命令超时，支持 Go duration 格式，例如 `30s`、`3m` |
| `MAX_UPLOAD_SIZE_MB` | `50` | 整个 multipart 请求体的大小上限，单位为 MiB，包含表单开销；1 MiB = 1,048,576 字节 |

配置值必须为正数，配置无效时服务会拒绝启动。默认请求体上限为 50 MiB，不代表恰好 50 MiB 的文件加上 multipart 开销后仍能上传。

请求头读取超时为 5 秒，整个上传请求的读取超时为 120 秒，空闲连接超时为 60 秒。总写入截止时间覆盖 120 秒上传窗口、配置的转换超时和 60 秒响应窗口。大文件上传、下载需要在这些限制内完成；如果使用反向代理，请同步检查代理的请求体大小和超时配置。

multipart 文件数据最多保留 1 MiB 在内存中，超出后写入 Go 进程使用的操作系统临时目录；请求结束时显式删除这些 multipart 临时文件。非文件表单字段受 Go multipart 解析器的独立限制约束。

LibreOffice 使用独立 profile 和任务临时目录。请求成功、失败、取消或超时后执行任务清理；删除失败时记录日志，留待遗留文件清理再次处理，定时清理会跳过正在使用的任务目录。每个服务实例应使用独立临时卷，不要让多个副本共用同一临时目录。

这些保护可以降低并发峰值，并在操作系统正常处理终止信号的情况下结束卡住的任务，**但不等于为每个进程设置了内存硬上限**。单个复杂文档仍可能消耗大量内存。命令超时会发起进程终止，但如果内核无法完成终止，例如进程处于不可中断 I/O 状态，就不能保证立即退出；清理和转换名额释放仍需等待直接子进程结束。

服务不限制临时文件占用的总磁盘空间，也不隔离 LibreOffice 对网络和文件系统的访问。上传大小限制不能替代适当的容器隔离与资源配置。

## Docker 部署

### 使用 docker run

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

`--init` 为容器提供 init 进程，用于回收孤儿子进程。它与任务进程组清理配合使用，不会设置内存限制，也不能解决所有内存不足问题。

### 字体挂载与诊断

把 `.ttf`、`.otf`、`.ttc` 文件放到宿主机 `fonts` 目录，挂载到 `/app/fonts`。容器启动时自动刷新字体缓存；添加字体后重启容器即可。字体按文件内部的字体族名称识别，仅修改文件名不会改变字体名称。

```bash
docker exec document-converter fc-match "Microsoft YaHei"
docker exec document-converter fc-list :lang=zh family style
```

服务不进行应用层字体名称替换。字体缺失时，由 LibreOffice 和 Fontconfig 选择替代字体，可能导致排版变化或缺字。对还原效果有要求时，应在符合字体许可的前提下安装或挂载原字体。

字体查询接口只读取当前字体缓存，不会安装字体或刷新缓存。

### 使用 Docker Compose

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

### 可选的内存上限

默认不设置容器内存硬上限。应根据宿主机容量、其他服务占用以及有代表性的文档测试结果决定限制值。例如，在 `docker run` 中添加 `--memory=2g`，或在 Compose 服务配置中添加 `mem_limit: 2g`。**2 GiB 仅为示例，不是适用于所有主机的推荐值。**

Docker 的交换空间策略需要单独配置。如果也需要限制 swap，请结合目标主机情况检查 `--memory-swap` 或 `memswap_limit`。

触及上限可能导致 LibreOffice 或容器被终止，当前转换任务也会丢失。`unless-stopped` 只在容器主进程退出时重启容器，不会因为某个子进程退出或服务仍存活但卡住就自动重启。

文档中的配置不会改变已经运行的容器。应用新代码与启动参数时，需要使用新镜像和新参数重新创建容器；仅重启旧容器不会加载新的程序，也不会补上 `--init`。

### 长期运行内存问题排查

如果再次出现整机卡顿或疑似 OOM，尽量先保存现场。现有证据不足以断定是本服务泄漏，重启后恢复也不能证明根因。

在 Linux Docker 宿主机上执行以下命令，内核日志可能需要 root 权限：

```bash
docker stats --no-stream document-converter
docker inspect --format '{{json .State}}' document-converter
docker inspect --format 'Memory={{.HostConfig.Memory}} MemorySwap={{.HostConfig.MemorySwap}} RestartCount={{.RestartCount}}' document-converter
docker top document-converter -eo pid,ppid,rss,args
docker logs --since 1h --tail 200 document-converter
free -h
journalctl -k --since "2 hours ago"
```

重点查找内核中的 `Out of memory`、`Killed process` 记录，在重启前保存被终止进程的 PID 和名称、容器状态、内存占用及进程数量。

仅凭容器的 `OOMKilled` 状态，不能直接证明或排除某个子进程发生过 OOM。应持续观察趋势，区分 Go 进程增长、LibreOffice 增长、并发峰值以及宿主机整体内存压力。进程参数和日志可能包含文件路径，对外提供前请先脱敏。

## 本地开发

```bash
go build -o document-converter .
./document-converter
```

测试使用 Go 测试可执行文件模拟外部转换命令，因此单元测试不要求安装 LibreOffice。Linux 进程组相关测试需要在 Linux 下执行。

这些测试验证的是资源控制行为，不验证文档渲染质量。请使用有代表性的文档，结合部署环境中的实际字体和 LibreOffice 版本检查转换效果。

```bash
go test ./...
```

## 许可证

本项目采用 MIT 许可证，详见 [LICENSE](LICENSE)。
