# Supervisor Exporter

Prometheus exporter for supervisord process monitoring. Zero configuration — automatically discovers and monitors all supervisor-managed processes.

## How It Works

```
supervisord (Unix Socket) ←── XML-RPC ──→ supervisor_exporter ←── /metrics ──→ Prometheus → Alertmanager → 通知
```

Every 30 seconds, the exporter queries `supervisor.getAllProcessInfo` via the local Unix socket, parses the response, caches the result in memory, and exposes it at `/metrics`. No fork, no exec, no disk I/O.

## Quick Start

### Download (Linux amd64)

```bash
curl -o /usr/local/bin/supervisor_exporter https://project-common.hk.ufileos.com/supervisor_exporter
chmod +x /usr/local/bin/supervisor_exporter
```

### Build (from source)

```bash
# 安装依赖
go mod tidy

# Linux 目标（生产部署）
GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o supervisor_exporter .

# macOS 目标（本地测试）
GOOS=darwin  GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w" -o supervisor_exporter_darwin .

# macOS ARM（Apple Silicon）
GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags="-s -w" -o supervisor_exporter_darwin_arm64 .
```

| 参数 | 作用 |
|------|------|
| `CGO_ENABLED=0` | 纯静态编译，不依赖 libc，跨平台无问题 |
| `-ldflags="-s -w"` | 去除调试符号，缩减二进制体积 (~5 MB) |
| `GOOS` / `GOARCH` | 交叉编译目标平台 |

### Deploy

```bash
# Copy binary
scp supervisor_exporter root@target:/usr/local/bin/

# Install systemd service (edit --web.listen-address to match the machine's IP)
scp supervisor_exporter.service root@target:/etc/systemd/system/
ssh root@target "systemctl daemon-reload && systemctl enable --now supervisor_exporter"

# Verify
./supervisor_exporter_darwin -h

# Verify (deployed Linux)
curl http://target:9266/metrics | grep supervisor_process_state
curl http://target:9266/healthz
```

### CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--web.listen-address` | `:9266` | HTTP listen address (production: bind internal IP) |
| `--supervisor.sock` | `/etc/supervisord.d/supervisor.sock` | Supervisor Unix socket path |

## Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `supervisor_process_state{name="..."}` | Gauge | 1 = healthy (RUNNING / STARTING / STOPPED), 0 = unhealthy |
| `supervisor_process_total` | Gauge | Total managed processes |
| `supervisor_exporter_up` | Gauge | Collection health (1 = OK, 0 = failing) |
| `supervisor_exporter_last_scrape_ts` | Gauge | Timestamp of last successful scrape |

## Endpoints

| Path | Description |
|------|-------------|
| `/` | HTML index |
| `/metrics` | Prometheus metrics |
| `/healthz` | Health check (200 OK or 503) |
| `/version` | Version string |

## State Mapping

Per [supervisord official documentation](http://supervisord.org/subprocess.html#process-states):

| Process State | Metric Value | Alerts |
|---------------|-------------|--------|
| RUNNING | 1 | No |
| STARTING | 1 | No (transient) |
| STOPPED | 1 | No (manual stop, not a crash) |
| BACKOFF | 0 | **Yes** |
| STOPPING | 0 | **Yes** |
| EXITED | 0 | **Yes** |
| FATAL | 0 | **Yes** |
| UNKNOWN | 0 | **Yes** |

Only abnormal exits (BACKOFF / EXITED / FATAL / UNKNOWN) trigger alerts. STOPPED is intentional and ignored.

## Prometheus Configuration

```yaml
# prometheus.yml
- job_name: 'supervisor'
  scrape_interval: 30s
  file_sd_configs:
    - refresh_interval: 1m
      files:
        - "/usr/local/prometheus/conf/supervisor.yml"
```

```yaml
# supervisor.yml
- targets: ["10.126.17.55:9266"]
  labels:
    project: afx_prod
    hostname: ad-afxgo1-alisg-0019
```

## Alert Rules

```yaml
groups:
  - name: supervisor-process-alert
    rules:
    - alert: SupervisorProcessDown
      expr: supervisor_process_state == 0
      for: 2m
      keep_firing_for: 5m
      labels:
        severity: P1
      annotations:
        summary: "{{ $labels.name }} 已停止 ({{ if $labels.hostname }}{{ $labels.hostname }}{{ else }}{{ $labels.instance }}{{ end }})"
        description: "{{ if $labels.hostname }}{{ $labels.hostname }}{{ else }}{{ $labels.instance }}{{ end }} 上 supervisor 进程 {{ $labels.name }} 异常退出，请登录服务器检查 supervisor 状态。"
```

## Security

- Zero fork/exec — no command execution possible
- Zero file I/O — no file read/write
- Zero external network — communicates only via local Unix socket
- Zero user input — all endpoints are parameterless
- Static binary — no dynamic linking, no shared libraries
- Systemd hardening — capabilities dropped, syscalls restricted, filesystem read-only

## Requirements

- Linux (amd64)
- Supervisor 3.0+
- Go 1.21+ (build only)

## License

MIT
